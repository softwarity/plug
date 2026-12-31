#!/usr/bin/env bash
# The stand-in, seen from inside the cluster: while a session serves a deployed
# name, the workload is stopped and what takes its place carries the session's
# network, its files and its log. The e2e legs read a cluster from the outside,
# by name; what is asserted here is only visible from where the cluster is
# (its container logs, its specs), so client and cluster share this machine.
#
#   scripts/ci/standin.sh <compose|swarm|kubernetes> <image>
#
# Runs anywhere docker does (a Mac included): the client is a container, the
# Swarm a docker in docker, Kubernetes a kind cluster. KEEP=1 leaves it all up.
#
# What is asserted, on each family:
#   - the workload is stopped: nothing consumes its queue during the session;
#   - what the local command writes, stdout and stderr, first line and last, is
#     in the workload's own log, where a collector reads it; --no-logs keeps it out;
#   - its name, files, volume and variables are served;
#   - the agent restarted under the session: all of that resumes;
#   - the session ended, or killed with -9: the workload is back, its spec
#     identical to the byte, and it consumes again.
# On compose: a container as the member (--dockerrun). On kubernetes: the same
# under Argo CD with self-heal: told to ignore what plug writes, for a chart that
# declares the command and one whose probes plug has to change, and not told.
set -euo pipefail

FAMILY=${1:?usage: standin.sh <compose|swarm|kubernetes> <image>}
IMAGE=${2:?usage: standin.sh <compose|swarm|kubernetes> <image>}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
ARGO_VERSION=v3.6.7
BUSYBOX=busybox:1.38
CLIENT=plug-standin-client
NAME=plug-standin   # the kind cluster, the docker in docker, the compose project
WORK=$(mktemp -d "${TMPDIR:-/tmp}/plug-standin.XXXXXX")
WORK=$(cd "$WORK" && pwd -P)
export KUBECONFIG="$WORK/kubeconfig"
PLATFORM=$(docker version -f '{{.Server.Os}}/{{.Server.Arch}}')

exec 3>&1 # where a verdict goes, from inside a silenced wait too
passed=0
say() { printf '\n== %s\n' "$*"; }
ok() { passed=$((passed + 1)); printf '  ok    %s\n' "$*"; }
die() { printf '  FAIL  %s\n' "$*" >&3; exit 1; }
# until_ok <seconds> <what> <command...>: true within the limit, or the end.
until_ok() {
  local limit=$1 what=$2 t0=$SECONDS
  shift 2
  until "$@" >/dev/null 2>&1; do
    [ $((SECONDS - t0)) -lt "$limit" ] || die "$what: still not true after ${limit}s"
    sleep 1
  done
  ok "$what ($((SECONDS - t0))s)"
}
has() { grep -qF -- "$2" <<<"$1"; }

finish() {
  local code=$?
  exec >&3 2>&3
  if [ $code -ne 0 ]; then
    say "the last session"; grep -v 'audit: tick' "$WORK/session.out" 2>/dev/null | tail -40 || true
    if [ -n "${before:-}" ]; then
      say "orders, before and now"
      printf '%s\n' "$before" > "$WORK/before"; wl_spec > "$WORK/now" 2>&1 || true
      if [ "$FAMILY" = kubernetes ]; then jq -S . "$WORK/before" > "$WORK/b.json"; jq -S . "$WORK/now" > "$WORK/n.json"; diff "$WORK/b.json" "$WORK/n.json" && echo identical
      else diff "$WORK/before" "$WORK/now" && echo identical; fi || true
    fi
    say "the workload's log"; wl_logs 2>&1 | tail -20 || true
    say "the agent"; agent_logs 2>&1 | tail -30 || true
    say "the cluster"; state 2>&1 | tail -60 || true
  fi
  if [ "${KEEP:-}" != 1 ]; then
    client_down
    down >/dev/null 2>&1 || true
    rm -rf "$WORK" || true
  fi
  exit $code
}

# pull <image>: from this machine, Google's cache of Docker Hub, or Docker Hub.
pull() {
  docker image inspect "$1" >/dev/null 2>&1 && return
  case "$1" in
    */*) docker pull -q "$1" >/dev/null ;;
    *) { docker pull -q "mirror.gcr.io/library/$1" >/dev/null 2>&1 && docker tag "mirror.gcr.io/library/$1" "$1"; } || docker pull -q "$1" >/dev/null ;;
  esac
}

# What the deployed workload runs: it answers "deployed", and consumes a queue,
# one line a second in its volume and one in its log.
WORKLOAD='mkdir -p /www; echo deployed > /www/index.html; httpd -p 8080 -h /www; trap "exit 0" TERM; while :; do echo consumed; echo c >> /data/queue; sleep 1; done'

# ---- the client -------------------------------------------------------------

# A mount whose server is gone holds the processes that use it, and the
# container with them, until the kernel gives up on it: unmounted first.
unmount_left() {
  docker exec "$CLIENT" sh -c 'grep " cifs " /proc/mounts | cut -d" " -f2 | while read -r m; do umount -f -l "$m"; done' >/dev/null 2>&1 || true
}
client_down() {
  docker inspect "$CLIENT" >/dev/null 2>&1 || return 0
  docker exec "$CLIENT" sh -c 'touch /tmp/stop; pkill plug; for i in 1 2 3 4 5 6 7 8; do pgrep plug || break; sleep 1; done' >/dev/null 2>&1 || true
  unmount_left
  for _ in 1 2 3 4 5 6 7 8 9 10; do docker rm -f "$CLIENT" >/dev/null 2>&1 && return; sleep 5; done
}
client_up() { # client_up <docker network>
  client_down
  # The session's directory at the same path here and there: --dockerrun hands
  # the daemon files plug writes in it.
  docker run -d --name "$CLIENT" --privileged --network "$1" -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$WORK:$WORK" -e TMPDIR="$WORK/tmp" -e PLUG_DOCKER_IMAGE="$IMAGE" -w /srv docker:cli sleep 100000 >/dev/null
  mkdir -p "$WORK/tmp"
  local c
  c=$(docker create "$IMAGE")
  docker cp "$c:/opt/plug/bin/plug-${PLATFORM%/*}-${PLATFORM#*/}" "$WORK/plug" >/dev/null
  docker rm "$c" >/dev/null
  docker cp "$WORK/plug" "$CLIENT:/usr/local/bin/plug" >/dev/null
  # The developer's process: says what it was given, serves "local", then runs
  # until told to stop.
  cat > "$WORK/app" <<'APP'
#!/bin/sh
rm -f /tmp/stop
echo "audit: started GREETING=$GREETING"
echo "audit: ca=$(cat "$CA")"
echo local-wrote > "$DATA_DIR/from-local"
echo "audit: on stderr" >&2
queue() { wc -l < "$DATA_DIR/queue" | tr -d ' '; }
echo "audit: queue-start=$(queue)"
mkdir -p /tmp/www && echo local > /tmp/www/index.html
busybox-web httpd -f -p 3000 -h /tmp/www &
i=0
while [ ! -e /tmp/stop ]; do i=$((i + 1)); echo "audit: tick $i"; sleep 1; done
echo "audit: queue-end=$(queue)"
kill $! 2>/dev/null
echo "audit: last line"
APP
  chmod +x "$WORK/app"
  docker cp "$WORK/app" "$CLIENT:/usr/local/bin/app" >/dev/null
  # Its web server: the client's own busybox has none.
  c=$(docker create $BUSYBOX-musl)
  docker cp "$c:/bin/busybox" "$WORK/bb" >/dev/null
  docker rm "$c" >/dev/null
  docker cp "$WORK/bb" "$CLIENT:/usr/local/bin/busybox-web" >/dev/null
}

session_pid=
session() { # session <plug arguments...>
  : > "$WORK/session.out"
  docker exec "$CLIENT" plug --host "$AGENT_HOST" --port "$AGENT_PORT" "$@" > "$WORK/session.out" 2>&1 &
  session_pid=$!
}
said() { grep -qF -- "$1" "$WORK/session.out"; }
running() { said 'audit: tick 3' || { kill -0 "$session_pid" 2>/dev/null || die "the session ended: $(tail -3 "$WORK/session.out")"; return 1; }; }
stop_session() {
  docker exec "$CLIENT" touch /tmp/stop
  wait "$session_pid" || die "the session ended with code $?"
  said 'audit: last line' || die "the session did not finish its command"
}
kill_session() {
  docker exec "$CLIENT" sh -c 'pkill -9 plug; pkill -9 -f "[/]usr/local/bin/app"; pkill -9 busybox-web; true'
  wait "$session_pid" 2>/dev/null || true
  unmount_left
}

# ---- compose ----------------------------------------------------------------

compose_file() { # the stack, for compose and for swarm
  echo the-ca > "$WORK/ca.pem"
  cat <<YML
services:
  plug:
    image: $AGENT_IMAGE_REF
    volumes: ["/var/run/docker.sock:/var/run/docker.sock"]
    networks: [net]
$1
  orders:
    image: $BUSYBOX
    environment: {DATA_DIR: /data, GREETING: hi, CA: /run/secrets/ca}
    command: ["sh", "-c", '$WORKLOAD']
    volumes: ["data:/data"]
    secrets: [ca]
    networks: [net]
    stop_grace_period: 3s
  peer:
    image: $BUSYBOX
    command: ["sleep", "100000"]
    networks: [net]
networks: {net: {}}
volumes: {data: {}}
secrets: {ca: {file: ./ca.pem}}
YML
}

compose_up() {
  AGENT_IMAGE_REF=$IMAGE compose_file "" > "$WORK/compose.yml"
  docker compose -p $NAME -f "$WORK/compose.yml" up -d --quiet-pull >/dev/null 2>&1
  AGENT_HOST=plug AGENT_PORT=22
  client_up ${NAME}_net
}
compose_down() {
  docker rm -f plug-sp-orders
  docker compose -p $NAME down -v --remove-orphans # by its labels: no file is needed
}
compose_wl_logs() { docker logs plug-sp-orders 2>&1 || docker logs $NAME-orders-1 2>&1; }
compose_wl_consuming() { [ "$(docker inspect -f '{{.State.Running}}' $NAME-orders-1)" = true ]; }
# What compose compares a container with, and what it runs.
compose_wl_spec() { docker inspect -f '{{.Id}} {{json .Config}} {{json .HostConfig}}' $NAME-orders-1; }
compose_peer() { docker exec $NAME-peer-1 wget -qO- -T 5 http://orders:8080/; }
compose_agent_restart() { docker restart $NAME-plug-1 >/dev/null; }
compose_agent_logs() { docker logs $NAME-plug-1; }
compose_leftovers() { docker ps -a --format '{{.Names}}' | grep -E '^plug-(sp|mnt)-orders' || true; }
compose_state() { docker ps -a; }

# ---- swarm ------------------------------------------------------------------

dind() { docker exec -i $NAME "$@"; }
swarm_up() {
  pull docker:dind
  docker network create $NAME >/dev/null
  docker run -d --name $NAME --privileged --network $NAME docker:dind >/dev/null
  until_ok 60 "the Swarm's docker answers" dind docker info
  dind docker swarm init --advertise-addr "$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' $NAME)" >/dev/null
  docker tag "$IMAGE" softwarity/plug:e2e
  docker save --platform "$PLATFORM" softwarity/plug:e2e $BUSYBOX | dind docker load >/dev/null
  AGENT_IMAGE_REF=softwarity/plug:e2e compose_file '    ports: ["2222:22"]' > "$WORK/stack.yml"
  docker cp "$WORK/stack.yml" $NAME:/stack.yml >/dev/null
  docker cp "$WORK/ca.pem" $NAME:/ca.pem >/dev/null
  dind docker stack deploy --detach=true --resolve-image never -c /stack.yml shop >/dev/null
  # Another application's plug, on a network of its own: it sees every service
  # of the Swarm, and reaches no session of this one.
  dind docker network create -d overlay elsewhere >/dev/null
  dind docker service create -d --name neighbour --network elsewhere --constraint node.role==manager \
    --mount type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock --no-resolve-image softwarity/plug:e2e >/dev/null
  AGENT_HOST=$NAME AGENT_PORT=2222
  client_up $NAME
}
swarm_down() { docker rm -f -v $NAME; docker network rm $NAME; }
swarm_task() { dind docker ps -q -f "name=shop_$1\\." | head -1; }
swarm_wl_logs() { dind docker logs "$(swarm_task orders)" 2>&1; }
swarm_wl_consuming() { swarm_wl_logs | tail -1 | grep -q consumed; }
swarm_wl_spec() { dind docker service inspect -f '{{json .Spec}}' shop_orders; }
swarm_peer() { dind docker exec "$(swarm_task peer)" wget -qO- -T 5 http://orders:8080/; }
swarm_agent_restart() { dind docker service update --force --detach=false shop_plug >/dev/null 2>&1; }
swarm_agent_logs() { dind docker service logs shop_plug; }
swarm_leftovers() { dind docker service ls --format '{{.Name}}' | grep -E '^plug-' || true; }
swarm_state() { dind docker service ls; dind docker service ps --no-trunc shop_orders; }

# ---- kubernetes -------------------------------------------------------------

NS=default
k() { kubectl -n "$NS" "$@"; }
kind_load() { # as in k8s-serve.sh: this machine's platform only
  docker save --platform "$PLATFORM" -o "$WORK/images.tar" "$@"
  kind load image-archive --name $NAME "$WORK/images.tar" >/dev/null 2>&1
  rm -f "$WORK/images.tar"
}
# orders_yaml <with|without>: the chart declares the command and probes plug
# answers as they are, or leaves the command to the image and declares what plug
# has to change: probes over TLS and by a command, a hook, and the timings of an
# application that is slow to start.
orders_yaml() {
  local image=$BUSYBOX command="command: [\"sh\", \"-c\", '$WORKLOAD']"
  local probes='readinessProbe: {httpGet: {path: /, port: web}, periodSeconds: 2}
          livenessProbe: {httpGet: {path: /, port: web}, periodSeconds: 5}'
  [ "$1" = with ] || { image=orders:e2e command="" probes='startupProbe: {httpGet: {path: /, port: 8443, scheme: HTTPS}, periodSeconds: 5, failureThreshold: 12}
          readinessProbe: {httpGet: {path: /, port: 8443, scheme: HTTPS}, initialDelaySeconds: 5, periodSeconds: 10}
          livenessProbe: {exec: {command: [wget, -qO-, "http://localhost:8080/"]}, periodSeconds: 5}
          lifecycle: {postStart: {exec: {command: [touch, /tmp/started]}}}'; }
  cat <<YML
apiVersion: v1
kind: Secret
metadata: {name: orders-tls}
stringData: {ca.pem: the-ca}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: orders-data}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 10Mi}}}
---
apiVersion: v1
kind: Service
metadata: {name: orders}
spec: {selector: {app: orders}, ports: [{name: http, port: 8080, targetPort: web}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: orders}
spec:
  selector: {matchLabels: {app: orders}}
  template:
    metadata: {labels: {app: orders}}
    spec:
      terminationGracePeriodSeconds: 5
      containers:
        - name: orders
          image: $image
          $command
          ports: [{name: web, containerPort: 8080}]
          env: [{name: DATA_DIR, value: /data}, {name: CA, value: /etc/tls/ca.pem}, {name: GREETING, value: hi}]
          $probes
          volumeMounts: [{name: data, mountPath: /data}, {name: tls, mountPath: /etc/tls}]
      volumes:
        - {name: data, persistentVolumeClaim: {claimName: orders-data}}
        - {name: tls, secret: {secretName: orders-tls}}
YML
}
agent_yaml() {
  local m
  m=$(sed -e 's|image: docker.io/softwarity/plug:latest|image: softwarity/plug:e2e|' \
          -e 's|imagePullPolicy: Always|imagePullPolicy: Never|' "$ROOT/deploy/plug-k8s.yaml")
  grep -q 'image: softwarity/plug:e2e' <<<"$m" && ! grep -q 'softwarity/plug:latest' <<<"$m" \
    || die "deploy/plug-k8s.yaml no longer has the image line this script rewrites"
  # The node port is one per cluster, and there is an agent per namespace here.
  [ -z "${1:-}" ] || m=$(sed -e "s|nodePort: 32222|nodePort: $1|" <<<"$m")
  printf '%s\n' "$m"
}
kubernetes_up() {
  docker tag "$IMAGE" softwarity/plug:e2e
  # Tried three times: the base comes from Docker Hub when the image is built,
  # and one 502 from the registry ended a job in which nothing of plug's had
  # run yet.
  local try
  for try in 1 2 3; do
    printf 'FROM alpine:latest\nRUN apk add --no-cache busybox-extras openssl && openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj /CN=orders -keyout /key.pem -out /cert.pem\nCMD ["sh", "-c", %s]\n' \
      "$(jq -Rn --arg c "openssl s_server -quiet -www -accept 8443 -key /key.pem -cert /cert.pem & $WORKLOAD" '$c')" | docker build -q -t orders:e2e - >/dev/null && break
    [ "$try" != 3 ] || die "the workload's image could not be built (its base is pulled from Docker Hub)"
    sleep 15
  done
  kind create cluster --name $NAME --wait 120s >/dev/null 2>&1 || die "kind did not come up"
  kind_load softwarity/plug:e2e orders:e2e $BUSYBOX
  agent_yaml | k apply -f - >/dev/null
  orders_yaml with | k apply -f - >/dev/null
  k run peer --image=$BUSYBOX --restart=Never -- sleep 100000 >/dev/null
  k rollout status --timeout=180s deploy/plug >/dev/null
  k rollout status --timeout=180s deploy/orders >/dev/null
  AGENT_HOST=$NAME-control-plane AGENT_PORT=32222
  client_up kind
}
kubernetes_down() { kind delete cluster --name $NAME; }
kubernetes_wl_logs() { k logs -l app=orders -c orders --tail=-1; }
kubernetes_wl_consuming() { kubernetes_wl_logs | tail -1 | grep -q consumed; }
kubernetes_wl_spec() { k get deploy orders -o json | jq -cS '[.spec, (.metadata.annotations | del(."deployment.kubernetes.io/revision", ."kubectl.kubernetes.io/last-applied-configuration")), .metadata.labels]'; }
kubernetes_peer() { k exec peer -- wget -qO- -T 5 http://orders:8080/; }
kubernetes_agent_restart() { k delete pod -l app=plug >/dev/null; k rollout status --timeout=90s deploy/plug >/dev/null; }
kubernetes_agent_logs() { k logs -l app=plug --tail=50; }
kubernetes_leftovers() { k get svc,pod -o name | grep -E 'plug-(sp|mnt)-orders' || true; }
kubernetes_state() { kubectl get pods,svc -A; kubectl -n argocd get applications -o json 2>/dev/null | jq -c '.items[] | [.metadata.name, .status.sync.status, .status.health.status, .status.conditions]'; k describe deploy orders; k get events --sort-by=.lastTimestamp | tail -15; }

# ---- the family's, under one name -------------------------------------------

for f in up down wl_logs wl_consuming wl_spec peer agent_restart agent_logs leftovers state; do
  eval "$f() { ${FAMILY}_$f \"\$@\"; }"
done
answers() { [ "$(peer 2>/dev/null)" = "$1" ]; }
log_has() { local l; l=$(wl_logs); has "$l" "$1"; }
back() { answers deployed && wl_consuming && [ "$(wl_spec)" = "$before" ]; }
clean() { [ -z "$(leftovers)" ]; }
ticks() { grep -o 'audit: tick [0-9]*' "$WORK/session.out" | tail -1; }
now_logged() { local t; t=$(ticks); sleep 2; log_has "$t"; }

took() { # the delay the takeover cost, as plug said it, left in d
  d=$(sed -n 's/.*taking the place of orders: done (\([0-9.]*\)s).*/\1/p' "$WORK/session.out" | head -1)
  said 'took the place of orders' || die "plug did not say that it took the place of orders"
  d=${d:-under 1} # too short for plug to report on
  ok "the workload's place was taken in ${d}s"
  [ -z "${GITHUB_STEP_SUMMARY:-}" ] || echo "- $FAMILY, $1: the workload's place taken in ${d}s" >> "$GITHUB_STEP_SUMMARY"
}

# in_place <what>: everything a session on orders gives, while it runs.
in_place() {
  until_ok 120 "$1: the command runs" running
  took "$1"
  said 'GREETING=hi' && said 'ca=the-ca' || die "$1: the workload's variables or files did not reach the command"
  ok "$1: the workload's variables and secret file reached the command"
  # What the workload carries of the session, where the orchestrator shows it to
  # whoever may look at the workload (the service's spec, the pod template): the
  # hash the stand-in knows its session by, never the token that opens it. On
  # plain Docker the stand-in is a container of its own, not this spec.
  if [ "$FAMILY" != compose ]; then
    ip_spec=$(wl_spec)
    case "$ip_spec" in
      *PLUG_STANDIN_TOKEN*) die "$1: the workload's spec carries the session's token" ;;
      *PLUG_STANDIN_KEY*) ok "$1: the workload's spec carries the hash of the session's token, not the token" ;;
      *) die "$1: the workload's spec carries nothing for the stand-in to know its session by" ;;
    esac
  fi
  until_ok 30 "$1: orders answers from here" answers local
  until_ok 15 "$1: the command's output is in the workload's log" log_has 'audit: tick 3'
  log_has 'audit: started' && log_has 'audit: on stderr' || die "$1: the first line or stderr is missing from the workload's log"
  ok "$1: from its first line, stderr included"
}
# given_back <what> <seconds>
given_back() {
  until_ok "$2" "$1: orders is back, exactly as it was" back
  until_ok 60 "$1: nothing of plug is left" clean
}

trap finish EXIT
pull $BUSYBOX; pull $BUSYBOX-musl; pull docker:cli
docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull -q "$IMAGE" >/dev/null

say "$FAMILY: the cluster"
client_down
down >/dev/null 2>&1 || true
up
until_ok 120 "orders runs" answers deployed
until_ok 60 "and consumes" wl_consuming
before=$(wl_spec)

say "a session"
session -s orders:8080:3000 app
in_place "session"
sleep 5
stop_session
q0=$(sed -n 's/.*queue-start=//p' "$WORK/session.out"); q1=$(sed -n 's/.*queue-end=//p' "$WORK/session.out")
[ -n "$q0" ] && [ "$q0" -gt 0 ] && [ "$q0" = "$q1" ] || die "the queue was consumed during the session ($q0 lines, then $q1)"
ok "nothing was consumed while it ran ($q0 lines, from start to end)"
given_back "session" 90

say "--no-logs"
session --no-logs -s orders:8080:3000 app
until_ok 120 "the command runs" running
sleep 2
! log_has audit || die "--no-logs: the command's output is in the workload's log"
ok "the workload's log has nothing of the command"
stop_session
given_back "--no-logs" 90

say "the agent restarts under the session"
session -s orders:8080:3000 app
in_place "restart"
agent_restart
until_ok 90 "the session resumes, orders answers from here" answers local
until_ok 60 "and so does the log" now_logged
stop_session
! said "No such file" || die "the volume did not outlive the agent"
given_back "restart" 90

if [ "$FAMILY" = swarm ]; then
  # Not every engine publishes the name a stand-in's share adds to a service
  # (29.4 leaves it out, 29.10 does not): the agent knows it by its tasks.
  # Windows, which mounts the share by its name, asks the agent for it.
  say "two replicas, one slower to stop"
  dind docker service update --detach=false --replicas 2 --env-add 'SLOT={{.Task.Slot}}' \
    --args "sh -c '$(sed 's/trap "exit 0" TERM/trap "[ \$SLOT = 1 ] || sleep 2; exit 0" TERM/' <<<"$WORKLOAD")'" shop_orders >/dev/null 2>&1
  until_ok 60 "replicas: orders runs" answers deployed
  before=$(wl_spec)
  session -s orders:8080:3000 app
  until_ok 120 "replicas: the command runs" running
  until_ok 20 "replicas: orders answers from here" answers local
  share=$(dind docker service inspect -f '{{json .Spec.TaskTemplate.Networks}}' shop_orders | grep -o 'plug-mnt-[a-z0-9-]*' | head -1)
  [ "$(dind docker exec -e SSH_ORIGINAL_COMMAND="resolve $share" "$(swarm_task plug)" plug-agent)" = found ] || die "replicas: the agent does not know the share's name, $share"
  ok "replicas: the share's name is known"
  stop_session
  given_back "replicas" 90
  dind docker service scale --detach=false shop_orders=1 >/dev/null 2>&1
  until_ok 60 "replicas: back to one" answers deployed
  before=$(wl_spec)

  say "another application's plug sweeps while the session lives"
  session -s orders:8080:3000 app
  in_place "neighbour"
  # Its spec and its task: the index of the service moves on its own.
  held() { wl_spec; swarm_task orders; }
  h0=$(held)
  # It looks at everything when it starts, and again past the grace it leaves a
  # session that does not answer.
  dind docker service update --force --detach=false neighbour >/dev/null 2>&1
  for _ in $(seq 1 45); do
    answers local || die "neighbour: orders no longer answers from here"
    sleep 1
  done
  [ "$(held)" = "$h0" ] || die "neighbour: the workload was touched during the session"
  ok "neighbour: the session's stand-in was left alone"
  stop_session
  given_back "neighbour" 90
fi

say "the session killed with -9"
session -s orders:8080:3000 app
in_place "kill"
kill_session
given_back "kill" 120

if [ "$FAMILY" = compose ]; then
  say "a container as the member (--dockerrun)"
  # The daemon mounts the files through a port of its own loopback, which has to
  # be plug's: the client on the host's network, as on a developer's machine.
  AGENT_HOST=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' $NAME-plug-1)
  client_up host
  session -s orders:8080:8080 --dockerrun docker run --rm --network ${NAME}_net --name plug-standin-app $BUSYBOX \
    sh -c 'echo "audit: from a container, ca=$(cat "$CA")"; mkdir /www; echo local > /www/index.html; httpd -p 8080 -h /www; i=0; while [ $i -lt 25 ]; do i=$((i+1)); echo "audit: tick $i"; sleep 1; done; echo "audit: last line"'
  until_ok 180 "the container runs" running
  said 'from a container, ca=the-ca' || die "the workload's secret file did not reach the container"
  ok "the workload's secret file reached the container"
  until_ok 20 "orders answers from the container" answers local
  until_ok 15 "its output is in the workload's log" log_has 'audit: tick 3'
  wait "$session_pid" || die "the session ended with code $?"
  given_back "--dockerrun" 90
fi

# ---- Argo CD ----------------------------------------------------------------

argo_install() {
  kubectl create namespace argocd >/dev/null
  curl -fsSL --retry 3 --retry-delay 2 -o "$WORK/argo.yaml" "https://raw.githubusercontent.com/argoproj/argo-cd/$ARGO_VERSION/manifests/install.yaml"
  # The images its pods run, brought by the runner and loaded into the node
  # BEFORE anything asks for them. A pod that pulls is one try at somebody
  # else's registry and then a back-off longer than the wait below:
  # public.ecr.aws refused redis twice in two days, and the stand-in job with
  # it ("ImagePullBackOff", argocd-redis). Here a pull is tried three times.
  # Not dex: it is scaled to nothing just below.
  # And where the registry itself refuses, the same image under its other
  # names: public.ecr.aws/docker/library is a copy of Docker Hub's official
  # images, and it answered "toomanyrequests: Rate exceeded" three times in a
  # row to the runner, where mirror.gcr.io and Docker Hub served the same
  # digest. What a refusal said is kept for the message.
  local img try lib said
  for img in $(grep -oE '^ +image: +[^ ]+' "$WORK/argo.yaml" | awk '{print $2}' | sort -u | grep -v /dex:); do
    for try in 1 2 3; do
      said=$(docker pull -q --platform "$PLATFORM" "$img" 2>&1 >/dev/null) && break
      case "$img" in
        public.ecr.aws/docker/library/*)
          lib=${img#public.ecr.aws/docker/library/}
          if docker pull -q --platform "$PLATFORM" "mirror.gcr.io/library/$lib" >/dev/null 2>&1; then
            docker tag "mirror.gcr.io/library/$lib" "$img" && break
          fi
          if docker pull -q --platform "$PLATFORM" "$lib" >/dev/null 2>&1; then
            docker tag "$lib" "$img" && break
          fi ;;
      esac
      [ "$try" != 3 ] || die "argocd: $img could not be pulled, three times, nor under its other names: $(printf '%s' "$said" | tail -1 | cut -c1-160)"
      sleep 15
    done
    kind_load "$img"
  done
  # And the node is told to use what it was given: the manifest asks to pull
  # its own image at every start, which is one more call to a registry per pod.
  sed -i.bak 's/imagePullPolicy: Always/imagePullPolicy: IfNotPresent/' "$WORK/argo.yaml" && rm -f "$WORK/argo.yaml.bak"
  kubectl -n argocd apply --server-side -f "$WORK/argo.yaml" >/dev/null
  # What syncs, and nothing else: no UI, no login, no notifications.
  kubectl -n argocd scale --replicas=0 deploy/argocd-server deploy/argocd-dex-server deploy/argocd-notifications-controller deploy/argocd-applicationset-controller >/dev/null
  kubectl wait --for=condition=Established --timeout=60s crd/appprojects.argoproj.io crd/applications.argoproj.io >/dev/null
  # The server, off, is what creates the default project.
  kubectl apply -f - >/dev/null <<'YML'
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata: {name: default, namespace: argocd}
spec: {sourceRepos: ["*"], destinations: [{namespace: "*", server: "*"}], clusterResourceWhitelist: [{group: "*", kind: "*"}]}
YML
  # A git server over HTTP, from the repository built here.
  mkdir -p "$WORK/git/www/cgi-bin"
  cat > "$WORK/git/www/cgi-bin/git" <<'CGI'
#!/bin/sh
export GIT_PROJECT_ROOT=/srv GIT_HTTP_EXPORT_ALL=1
exec git -c safe.directory='*' http-backend
CGI
  chmod +x "$WORK/git/www/cgi-bin/git"
  printf 'FROM alpine/git:latest\nRUN apk add --no-cache busybox-extras git-daemon\nCOPY www /www\nRUN git config --system safe.directory "*" && git init -q --bare -b main /srv/repo.git && git -C /srv/repo.git config http.receivepack true\nENTRYPOINT ["httpd", "-f", "-p", "3000", "-h", "/www"]\n' > "$WORK/git/Dockerfile"
  for try in 1 2 3; do
    docker build -q -t plug-git:e2e "$WORK/git" >/dev/null && break
    [ "$try" != 3 ] || die "the git server's image could not be built (its base is pulled from Docker Hub)"
    sleep 15
  done
  kind_load plug-git:e2e
  kubectl -n argocd create deployment git --image=plug-git:e2e >/dev/null
  kubectl -n argocd patch deploy git --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Never"}]' >/dev/null
  kubectl -n argocd expose deploy git --port=3000 >/dev/null
  local d
  for d in deploy/git deploy/argocd-repo-server deploy/argocd-redis statefulset/argocd-application-controller; do
    kubectl -n argocd rollout status --timeout=240s "$d" >/dev/null || {
      # Why, said before the cluster is gone: what each pod is waiting for and
      # the last things that happened to them. This fixture is somebody else's
      # software pulled from somebody else's registry, and "did not come up"
      # alone named neither the image nor the reason.
      kubectl -n argocd get pods -o wide 2>&1 | sed 's/^/    /'
      kubectl -n argocd get events --sort-by=.lastTimestamp 2>&1 | tail -15 | cut -c1-220 | sed 's/^/    /'
      die "argocd: $d did not come up"
    }
  done
}
git_push() { # git_push: what is in $WORK/repo, as the repository's main
  COPYFILE_DISABLE=1 tar -C "$WORK/repo" -cf - . | kubectl -n argocd exec -i deploy/git -- sh -c '
    rm -rf /tmp/w && git clone -q /srv/repo.git /tmp/w 2>/dev/null; cd /tmp/w && tar -xf - &&
    git add -A && git -c user.name=ci -c user.email=ci@example.com commit -qm change && git push -q origin HEAD:main'
}
argo_app() { # argo_app <namespace> <path> <ignore: yes|no>
  local ignore="" options="CreateNamespace=true"
  if [ "$3" = yes ]; then
    ignore='ignoreDifferences: [{group: apps, kind: Deployment, managedFieldsManagers: [plug]}]'
    options="$options, RespectIgnoreDifferences=true"
  fi
  kubectl apply -f - >/dev/null <<YML
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: $1, namespace: argocd}
spec:
  project: default
  source: {repoURL: "http://git.argocd.svc:3000/cgi-bin/git/repo.git", path: $2, targetRevision: main}
  destination: {server: "https://kubernetes.default.svc", namespace: $1}
  syncPolicy: {automated: {selfHeal: true, prune: true}, syncOptions: [$options]}
  $ignore
YML
}
argo_refresh() { kubectl -n argocd annotate --overwrite application "$NS" argocd.argoproj.io/refresh=hard >/dev/null; }
argo_status() { kubectl -n argocd get application "$NS" -o jsonpath='{.status.sync.status}/{.status.health.status}'; }
argo_synced() { [ "$(argo_status)" = Synced/Healthy ]; }
argo_revision() { kubectl -n argocd get application "$NS" -o jsonpath='{.status.sync.revision}'; }
marker_synced() { [ "$(k get configmap marker -o jsonpath='{.data.commit}' 2>/dev/null)" = "$1" ]; }
unrelated_sync() { # a commit that has nothing to do with the workload
  marker=$((marker + 1))
  local p
  for p in with without; do
    printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {name: marker}\ndata: {commit: "%s"}\n' "$marker" > "$WORK/repo/$p/marker.yaml"
  done
  git_push
  argo_refresh
  until_ok 120 "$NS: Argo CD synced an unrelated commit" marker_synced "$marker"
  sleep 5
}
argo_case() { # argo_case <namespace> <path> <ignore> <node port>
  NS=$1
  say "Argo CD, self-heal: $1"
  argo_app "$1" "$2" "$3"
  until_ok 180 "$1: Synced and Healthy" argo_synced
  agent_yaml "$4" | k apply -f - >/dev/null
  k run peer --image=$BUSYBOX --restart=Never -- sleep 100000 >/dev/null
  k rollout status --timeout=90s deploy/plug >/dev/null
  AGENT_PORT=$4
  until_ok 60 "$1: orders runs" answers deployed
  before=$(wl_spec)
}

if [ "$FAMILY" = kubernetes ]; then
  say "a gRPC probe"
  k apply -f - >/dev/null <<'YML'
apiVersion: v1
kind: Pod
metadata: {name: grpc-probe}
spec:
  containers:
    - name: standin
      image: softwarity/plug:e2e
      imagePullPolicy: Never
      command: [plug-agent, stand-in]
      env: [{name: PLUG_STANDIN_KEY, value: none}]
      readinessProbe: {grpc: {port: 14450, service: orders}, periodSeconds: 1}
YML
  k wait --for=condition=Ready --timeout=30s pod/grpc-probe >/dev/null || die "the stand-in does not answer a gRPC probe"
  ok "the stand-in answers the kubelet's gRPC probe"
  k delete pod grpc-probe --now >/dev/null

  say "Argo CD $ARGO_VERSION"
  argo_install
  marker=0
  mkdir -p "$WORK/repo/with" "$WORK/repo/without"
  orders_yaml with > "$WORK/repo/with/orders.yaml"
  orders_yaml without > "$WORK/repo/without/orders.yaml"
  git_push
  ok "Argo CD and its repository run"

  # The one rule, on a chart that declares what plug has to change in the
  # probes: ignored too, whatever it is, and Argo CD sees no difference.
  argo_case argo-probes without yes 32301
  session -s orders:8080:3000 app
  in_place argo-probes
  # The deployed pod goes once the stand-in is ready: with the workload's own
  # timings that alone was over ten seconds.
  [ "${d%.*}" = "under 1" ] || [ "${d%.*}" -lt 10 ] || die "argo-probes: ${d}s to take the place"
  unrelated_sync
  answers local && now_logged || die "argo-probes: the stand-in did not outlive a sync"
  ok "argo-probes: the stand-in outlived it"
  until_ok 60 "argo-probes: Argo CD sees no difference during the session" argo_synced
  stop_session; given_back argo-probes 90

  # The same rule, on a chart that declares the command.
  argo_case argo-ignored with yes 32302
  session -s orders:8080:3000 app
  in_place argo-ignored
  unrelated_sync
  answers local && now_logged || die "argo-ignored: the stand-in did not outlive a sync"
  ok "argo-ignored: the stand-in outlived it"
  until_ok 60 "argo-ignored: Argo CD sees no difference during the session" argo_synced
  stop_session
  # Argo CD's own note of what it last applied says what it saw, the stand-in's
  # command included, until its next sync: the workload is compared without.
  given_back argo-ignored 90
  # The rule names plug, not the command: nothing is plug's once the session is
  # over, and the next change of the command in git is deployed as ever.
  sed -i.bak 's|echo deployed >|echo released >|' "$WORK/repo/with/orders.yaml" && rm "$WORK/repo/with/orders.yaml.bak"
  git_push; argo_refresh
  until_ok 120 "argo-ignored: a change of the command in git is deployed after it" answers released
  sed -i.bak 's|echo released >|echo deployed >|' "$WORK/repo/with/orders.yaml" && rm "$WORK/repo/with/orders.yaml.bak"
  git_push

  # The same without the rule: Argo CD puts the workload back at once, and the
  # Service with it. The session says what to write and where, the command runs,
  # and the workload is what git says it is.
  argo_case argo-reverted with no 32303
  session -s orders:8080:3000 app
  told() { said 'tell it to leave what the field manager "plug" writes'; }
  until_ok 180 "argo-reverted: plug says what Argo CD must ignore" told
  until_ok 120 "argo-reverted: the command runs all the same" running
  wl_consuming || die "argo-reverted: the workload is not back"
  stop_session; given_back argo-reverted 90
fi

say "$passed checks passed"
