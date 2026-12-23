#!/usr/bin/env bash
# shellcheck shell=bash disable=SC2154 # the globals come from lib.sh and the setup state
# workload env: the other direction of env passthrough. A -s that takes a
# deployed service's place hands the command that service's environment, by
# default. tko-<os> carries two canaries nothing else has. Three assertions,
# one takeover each: the workload's variable reaches the command; a variable
# the caller set with the same key loses to the cluster; --no-env hands over
# nothing. The 5th field is the same mounted file named by an ARGUMENT at its
# cluster path, which plug repoints at the workload's share,
# which serves the file live. Then --no-env=KEY (one key held back) and -c --env-of (a running
# workload read without parking it). Each session is bounded and ends by
# itself. Sourced by scripts/ci/e2e-matrix.sh after lib.sh.
do_workloadenv() {
  echo "=== workload env: the deployed service's environment reaches the command ==="
  # One target and one agent port PER LEG, not per OS: the arm64 leg is Linux
  # and runs on the same compose cluster as the ubuntu leg, concurrently. Keyed
  # by OS alone, both took tko-linux on agent port 18099 within the same
  # minute, the second takeover queued behind the first until its alarm killed
  # it, and the cell went red on both legs, with nothing to say. That cost the
  # publication run of 2.16.1. lib.sh keys tko_name/tko_port/tko_fwd on $leg.
  local tname="$tko_name" tport="$tko_port" tfwd="$tko_fwd"
  # Three takeovers of the same name, back to back. Each one parks tko-<os>
  # and its teardown restores it, and the next must not start until that
  # restore has landed: the first run of this cell had the first and third
  # sessions answer nothing at all, on the arm64 leg, because they hit the
  # previous session's teardown still in flight. takeover waits the same way.
  tko_probe() { prober_fetch "http://$tname:$tport/"; }
  restored() { # until the deployed service answers again, or give up after 30s
    retry_until 10 3 "deployed-$tname" tko_probe && return 0
    echo "--- workload env: $tname was not restored between sessions (prober said '${ru_out:-nothing}')"
    return 1
  }
  # The child's line: the four canaries from the environment, then the file
  # an argument names at its CLUSTER path ($1 inside bash -c), which only
  # resolves here once plug has repointed it. MSYS: Git Bash would otherwise
  # turn the cluster path into a Windows path before plug ever saw it.
  local probe='echo "${E2E_DEPLOYED:-unset}/${SHARED_KEY:-unset}/${FROM_SECRET:-unset}/$(cat "${CERT_FILE:-/none}" 2>/dev/null || echo unset)/$(cat "$1" 2>/dev/null || echo unset)"'
  # Where the canary file is mounted: docker's secret path on compose, a
  # chosen target on swarm and k8s (e2e/*.cluster.y*ml, CERT_FILE beside it).
  local certarg=/run/plug-test/ca
  [ "$family" = compose ] && certarg=/run/secrets/tkofile
  local noconv="MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL=/run/"
  wenv() { # $1 = extra plug flags, $2 = a caller variable or "", prints DEPLOYED/SHARED as the child saw them
    restored || true
    # plug's own lines (took over, the agent's notes, N variable(s) given) go
    # to a file, printed only when the cell fails: three k8s legs answered
    # "unset" for every variable and the log held nothing to say why.
    env $2 $noconv perl -e 'alarm 120; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" $1 -s "$tname:$tfwd:$tfwd" \
      bash -c "$probe" _ "$certarg" 2>>/tmp/wenv.err | tr -d '\r' | tail -1
  }
  : > /tmp/wenv.err
  local r1 r2 r3 r4 r5
  r1="$(wenv "" "")"
  r2="$(wenv "" "SHARED_KEY=from-the-caller")"
  r3="$(wenv "--no-env" "")"
  # The escape hatch: the cluster wins by DEFAULT (r2), but --no-env=SHARED_KEY
  # holds that one key back to the caller's own value while the rest still comes
  # from the cluster.
  r5="$(wenv "--no-env SHARED_KEY" "SHARED_KEY=from-the-caller")"
  # And without parking anything: a -c with --env-of reads the environment of
  # a workload that is RUNNING, found by its name rather than by a receipt.
  # The same three canaries, from the same service, with nothing taken over.
  restored || true
  r4="$(env $noconv perl -e 'alarm 60; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of "$tname" \
    bash -c "$probe" _ "$certarg" 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
  # Kubernetes only: a DISTROLESS workload (tko-dl, no cat, no ls), read with
  # -c --env-of, so the legs share it without parking it. Its envFrom
  # ConfigMap, Secret key, fieldRef (the WORKLOAD's pod name, not the plug
  # pod's) and the $(VAR) built on it, an optional reference to a Secret that
  # does not exist (absent), its mounted file through the variable and through
  # an argument. Then what only the workload's IMAGE knows, since the plug pod
  # it is read through is its clone: ECHO_TEXT, an ENV of http-echo's
  # Dockerfile, and SSL_CERT_FILE, an ENV of it too that the spec overrides
  # (the spec's value wins, as in the workload). Elsewhere the field reads as
  # passed.
  local r6="skipped" want6="skipped"
  if [ "$family" = k8s ]; then
    want6="from-a-configmap/from-a-secret/workload/expanded/absent/from-a-file/from-a-file/hello-world/spec-wins"
    local dlprobe='echo "${DL_FROM_CM:-unset}/${DL_SECRET:-unset}/$(case "$POD_NAME" in (tko-dl-*) echo workload;; (*) echo "pod:${POD_NAME:-unset}";; esac)/$([ "$DL_EXPANDED" = "pod=$POD_NAME" ] && echo expanded || echo "not:$DL_EXPANDED")/${DL_OPT-absent}/$(cat "${CERT_FILE:-/none}" 2>/dev/null || echo unset)/$(cat "$1" 2>/dev/null || echo unset)/${ECHO_TEXT:-unset}/${SSL_CERT_FILE:-unset}"'
    r6="$(env $noconv perl -e 'alarm 120; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of tko-dl \
      bash -c "$dlprobe" _ /run/plug-test/ca 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
  fi
  # FROM_SECRET is the one that proves the read is of the RUNNING process: on
  # Kubernetes it is a secretKeyRef, which the pod spec cannot answer, so a
  # collector that fell back to the spec (no pods/exec, or a handshake the API
  # server maps to the wrong verb) hands it over empty and this cell goes red.
  if [ "$r1" = "from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file" ] && [ "$r2" = "from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file" ] && [ "$r3" = "unset/unset/unset/unset/unset" ] && [ "$r4" = "from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file" ] && [ "$r5" = "from-the-cluster/from-the-caller/from-a-secret/from-a-file/from-a-file" ] && [ "$r6" = "$want6" ]; then
    echo "workload env OK: projected ($r1), the CLUSTER wins over the caller ($r2), --no-env hands over nothing ($r3), -c --env-of reads a running one ($r4), --no-env=SHARED_KEY keeps the caller value ($r5); the 4th field is a MOUNTED FILE, projected and read at its path, the 5th the same file named by an argument at its cluster path; distroless ($r6)"
    sum "**workload env (projected+file, cluster wins, --no-env, --no-env=KEY, -c --env-of, distroless)** ✅"
    grep "to resolve here" /tmp/wenv.err | sed 's/^/    /' || true
  else
    echo "--- workload env FAIL: projected='$r1' (want from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file) cluster-wins='$r2' (want from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file) no-env='$r3' (want unset/unset/unset/unset/unset) env-of='$r4' (want from-the-cluster/cluster-value/from-a-secret/from-a-file/from-a-file) no-env-key='$r5' (want from-the-cluster/from-the-caller/from-a-secret/from-a-file/from-a-file) distroless='$r6' (want $want6)"
    echo "    --- what plug said across the four sessions ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -vE "using cluster version|serving |path verified|proving the path" | head -24 | sed "s/^/    /"
    sum "**workload env (projected+file, caller wins, --no-env, -c --env-of)** ❌: \`$r1\` · \`$r2\` · \`$r3\` · \`$r4\` · distroless \`$r6\`"; return 1
  fi
  # The same file where a FILE of the project writes its pod path, and no
  # variable and no argument names it. Four ways, one session, nothing parked:
  # a .env line and a ${NAME:-default} (plug sets the variable the file
  # names), a Spring application.yml (plug builds the variable from the key),
  # and a configuration file the command names (the command gets a copy with
  # the path repointed, and the project's own file is not written).
  local hproj hprobe r12 want12="from-a-file/from-a-file/from-a-file/from-a-file/untouched"
  hproj="$(mktemp -d)"
  printf 'E2E_DOTENV_CA=%s\n' "$certarg" > "$hproj/.env"
  printf 'ca ${E2E_HARD_CA:-%s}\n' "$certarg" > "$hproj/app.conf"
  printf 'e2e:\n  tls:\n    ca-file: %s\n' "$certarg" > "$hproj/application.yml"
  printf 'ca %s;\n' "$certarg" > "$hproj/proxy.conf"
  hprobe='f="${1#--config=}"; echo "$(cat "${E2E_DOTENV_CA:-/none}" 2>/dev/null || echo unset)/$(cat "${E2E_HARD_CA:-/none}" 2>/dev/null || echo unset)/$(cat "${E2E_TLS_CA_FILE:-/none}" 2>/dev/null || echo unset)/$(cat "$(sed -n "s/^ca \(.*\);\$/\1/p" "$f")" 2>/dev/null || echo unset)"'
  restored || true
  r12="$(cd "$hproj" && env $noconv perl -e 'alarm 60; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of "$tname" \
    bash -c "$hprobe" _ --config=proxy.conf 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
  if [ "$(cat "$hproj/proxy.conf")" = "ca $certarg;" ]; then r12="$r12/untouched"; else r12="$r12/WRITTEN"; fi
  rm -rf "$hproj"
  if [ "$r12" = "$want12" ]; then
    echo "workload env OK: a path written in a file of the project is served too ($r12): .env, \${NAME:-default}, a Spring key, a copy of the configuration file the command names"
    sum "**workload env, paths written in files (.env, placeholder, Spring key, copied config)** ✅"
  else
    echo "--- workload env FAIL: paths written in files: '$r12' (want $want12)"
    echo "    --- what plug said ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -vE "using cluster version|serving |path verified|proving the path" | tail -14 | sed "s/^/    /"
    sum "**workload env, paths written in files** ❌: \`$r12\`"; return 1
  fi
  # Compose and Swarm: that file reached the process through the workload's
  # share, as on Kubernetes: every session above that handed the file over
  # says "served live".
  if [ "$family" != k8s ]; then
    if grep -q "mounted file path(s) served live" /tmp/wenv.err; then
      echo "workload env OK: on $family the secret file is served live from the workload's share, nothing copied here"
      sum "**workload env, $family (the secret file served live over the share, no copy)** ✅"
    else
      echo "--- workload env FAIL: on $family the secret file did not come through the workload's share"
      echo "    --- what plug said ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -E "live|share|mount" | tail -16 | sed "s/^/    /"
      sum "**workload env, $family (share)** ❌: the file was not served"; return 1
    fi
  fi
  # Kubernetes only: the workload's files are LIVE. A takeover or an --env-of
  # mounts the workload's share (its Secret and ConfigMap files, its volumes,
  # served by its clone), so a Secret rotated in the middle of the session is
  # what the process reads next, once the kubelet has synced it (a minute or
  # so), without restarting anything. The session's own process rotates this
  # leg's key of live-files through chaos (in the cluster, reached by name
  # like any service), then reads $LIVE_DIR/<leg>, repointed at the share,
  # every 2s for up to 150s. The value is new for every run, so a previous
  # run's rotation can never pass for this one.
  # Before it rotates anything, the same process lists and reads the
  # workload's two other Secrets, twin-a and twin-b, which each hold a ca.crt:
  # every volume must show its own files, though each is a filesystem of its
  # own whose inodes repeat the others'.
  if [ "$family" = k8s ]; then
    local fresh r9
    fresh="rotated-$leg-$$-$(date +%s)"
    local liveprobe='f="$LIVE_DIR/'"$leg"'"; before="$(cat "$f" 2>/dev/null)"
      [ -n "$before" ] || { echo "unread:${LIVE_DIR:-unset}"; exit 0; }
      twins="$(ls "$TWIN_A" 2>&1 | tr "\n" " ")$(cat "$TWIN_A/ca.crt" 2>/dev/null)/$(cat "$TWIN_A/tls.crt" 2>/dev/null) $(ls "$TWIN_B" 2>&1 | tr "\n" " ")$(cat "$TWIN_B/ca.crt" 2>/dev/null)/$(cat "$TWIN_B/token" 2>/dev/null)"
      [ "$twins" = "ca.crt tls.crt a-ca/a-crt ca.crt token b-ca/b-token" ] || { echo "twins:$twins"; exit 0; }
      curl -s --max-time 15 "http://chaos:8095/rotate-secret?name=live-files&key='"$leg"'&value='"$fresh"'" | grep -q rotated || { echo "not-rotated"; exit 0; }
      i=0; while [ "$i" -lt 75 ]; do
        [ "$(cat "$f" 2>/dev/null)" = "'"$fresh"'" ] && { echo "seen after $((i * 2))s"; exit 0; }
        sleep 2; i=$((i + 1))
      done; echo "stale:$(cat "$f" 2>/dev/null)"'
    r9="$(env $noconv perl -e 'alarm 240; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of live-files \
      bash -c "$liveprobe" 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
    case "$r9" in
      "seen after "*)
        echo "workload env OK: a Secret rotated mid-session reached the process through the workload's share, $r9"
        sum "**workload env, live files (a Secret rotated mid-session, read through the share: $r9)** ✅" ;;
      "twins:"*)
        echo "--- workload env FAIL: two volumes of one workload do not each show their own files: '${r9#twins:}' (want 'ca.crt tls.crt a-ca/a-crt ca.crt token b-ca/b-token')"
        sum "**workload env, live files** ❌: volumes mixed up, \`${r9#twins:}\`"; return 1 ;;
      *)
        echo "--- workload env FAIL: the Secret rotated mid-session never reached the process: '$r9' (want 'seen after Ns')"
        echo "    --- what plug said ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -vE "using cluster version|serving |path verified|proving the path" | tail -16 | sed "s/^/    /"
        sum "**workload env, live files** ❌: \`$r9\`"; return 1 ;;
    esac
    # Two sessions AT ONCE, each on its own workload's share. A first session
    # holds live-files' share mounted (it says so, then waits for a file)
    # while a second one mounts tko-dl's and reads its file. Every mount is
    # reached at 127.0.0.1 through its forward, and macOS keeps one SMB
    # session per server and user: under one user for all, the second mount
    # was refused (Authentication error) for as long as the first one stayed.
    local go="/tmp/two-sessions-go.$$" aout="/tmp/two-sessions-a.$$" apid r10 r11 i=0
    rm -f "$go" "$aout"
    local holdprobe='echo "held:$(cat "$TWIN_A/ca.crt" 2>/dev/null)"; i=0; while [ ! -f "$TWO_GO" ] && [ "$i" -lt 100 ]; do sleep 1; i=$((i + 1)); done; echo "after:$(cat "$TWIN_B/token" 2>/dev/null)"'
    env $noconv TWO_GO="$go" perl -e 'alarm 200; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of live-files \
      bash -c "$holdprobe" >"$aout" 2>>/tmp/wenv.err &
    apid=$!
    while ! grep -q "^held:" "$aout" 2>/dev/null && [ "$i" -lt 90 ] && kill -0 "$apid" 2>/dev/null; do sleep 1; i=$((i + 1)); done
    r10="$(tr -d '\r' <"$aout" | grep "^held:" | tail -1)"
    r11="not-run"
    if [ "$r10" = "held:a-ca" ]; then
      r11="$(env $noconv perl -e 'alarm 120; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of tko-dl \
        bash -c 'cat "${CERT_FILE:-/none}" 2>/dev/null || echo unset' 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
    fi
    : >"$go"; wait "$apid" 2>/dev/null
    r10="$r10/$(tr -d '\r' <"$aout" | grep "^after:" | tail -1)"
    rm -f "$go" "$aout"
    if [ "$r10" = "held:a-ca/after:b-token" ] && [ "$r11" = "from-a-file" ]; then
      echo "workload env OK: two sessions at once each read their own workload's share (the first held live-files' while the second read tko-dl's: $r11)"
      sum "**workload env, two sessions at once (each its own share)** ✅"
    else
      echo "--- workload env FAIL: two sessions at once: the first said '$r10' (want 'held:a-ca/after:b-token'), the second read '$r11' (want 'from-a-file')"
      echo "    --- what plug said ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -vE "using cluster version|serving |path verified|proving the path" | tail -16 | sed "s/^/    /"
      sum "**workload env, two sessions at once** ❌: first \`$r10\` · second \`$r11\`"; return 1
    fi
  fi
  # Swarm only: a DISTROLESS service (tko-dl in e2e/swarm.cluster.yml: no
  # shell, no ls, no cat). Its secret and its config are served by the
  # share's helper service, which declares them too, never read in its task;
  # the ENV its IMAGE declares (ECHO_TEXT)
  # arrives beside its spec's; the spec's SSL_CERT_FILE wins over the image's
  # and, naming the secret, is repointed into the share; the
  # config is named by an argument. With -c --env-of on every leg (nothing is
  # parked, so the legs share it), and taken over (-s) on the Linux leg alone
  # (one service, so one leg parks it): there it is at 0 replicas while it is
  # read, with no task to read anything in.
  if [ "$family" = swarm ]; then
    local want7="hello-world/from-a-file/from-a-file" r7 r8="skipped" want8="skipped"
    local swprobe='echo "${ECHO_TEXT:-unset}/$(cat "${SSL_CERT_FILE:-/none}" 2>/dev/null || echo unset)/$(cat "$1" 2>/dev/null || echo unset)"'
    r7="$(env $noconv perl -e 'alarm 120; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of tko-dl \
      bash -c "$swprobe" _ /run/plug-test/ca 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
    if [ "$leg" = linux ]; then
      want8="$want7"
      r8="$(env $noconv perl -e 'alarm 120; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -s "tko-dl:$tfwd:$tfwd" \
        bash -c "$swprobe" _ /run/plug-test/ca 2>>/tmp/wenv.err | tr -d '\r' | tail -1)"
    fi
    if [ "$r7" = "$want7" ] && [ "$r8" = "$want8" ]; then
      echo "workload env OK on a distroless Swarm service: -c --env-of ($r7), takeover ($r8): the image's ENV, the spec's over the image's, the secret and the config through the share"
      sum "**workload env, distroless Swarm service (image ENV, secret and config through the share, -c --env-of and -s)** ✅"
    else
      echo "--- workload env FAIL on the distroless Swarm service: env-of='$r7' (want $want7) takeover='$r8' (want $want8)"
      echo "    --- what plug said ---"; grep -E "^\[plug\]" /tmp/wenv.err | grep -vE "using cluster version|serving |path verified|proving the path" | tail -16 | sed "s/^/    /"
      sum "**workload env, distroless Swarm service** ❌: env-of \`$r7\` · takeover \`$r8\`"; return 1
    fi
  fi
}
