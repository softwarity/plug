#!/usr/bin/env bash
# Bring up the e2e "cluster", KUBERNETES FLAVOR, on this runner and keep it
# alive: the k8s twin of cluster-serve.sh, used by .github/workflows/k8s-for.yml
# (through _cluster.yml). A kind cluster stands in for the real thing: upstream
# Kubernetes in a Docker container, NodePorts published on the runner via
# e2e/kind-config.yaml, so a remote runner on the tailnet reaches the agent at
# <tailnet-ip>:2222 and the gateway at :18090, the exact contract of the
# compose cluster.
#
# The agent is applied from deploy/plug-k8s.yaml, the PUBLISHED manifest
# (ServiceAccount, the full namespace-scoped RBAC: Services, Endpoints,
# EndpointSlices, Deployments, pods and pods/exec, PVC reads; NodePort) with
# only the image swapped to softwarity/plug:e2e, which is the image ci.yml
# published for this commit (pulled by the workflow, never built here), so
# every push blesses the file users deploy. The per-leg agents (previous
# release, crash-test) get that same Role and RoleBinding, extracted from the
# manifest below, so no copy of it can drift. The services come from
# e2e/k8s.cluster.yaml (same names/ports as compose).
#
# Idles while the caller run lives (scripts/ci/idle-until-caller-done.sh),
# PLUG_CLUSTER_TTL being the backstop.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
# shellcheck source=scripts/ci/build-e2e-images.sh
. "$root/scripts/ci/build-e2e-images.sh"

# kind_load puts images into the kind node as the runner's platform only.
# `kind load docker-image` imports with --all-platforms, and a Docker on the
# containerd image store keeps a multi-arch image's whole index but only the
# content of the platform it pulled: the import then stops on the first
# manifest it cannot find (the arm64 one of hashicorp/http-echo, on an amd64
# runner, in December 2026, when a new month's image cache was pulled afresh).
# Saved with --platform, the archive names only what is there.
kind_load() {
  local platform archive
  platform="$(docker version -f '{{.Server.Os}}/{{.Server.Arch}}')"
  archive="$(mktemp)"
  docker save --platform "$platform" -o "$archive" "$@"
  kind load image-archive "$archive"
  rm -f "$archive"
}

# Two phases (see "Prepare the cluster" in _cluster.yml): `prepare` is all that
# does not need the tested image, the kind cluster and the images it runs, and
# runs while ci.yml is still building that image; the serve phase loads the
# tested image, deploys and idles. Run alone, the serve phase prepares first.
prepare() {
  # Pinned, checksummed and retried, because this binary is written as ROOT into
  # /usr/local/bin and then run, and it sat on the critical path of the three k8s
  # legs with none of the three.
  #
  # Pinned: `latest` meant an upstream release could change what kind-config.yaml
  # means, or what --wait does, and turn the whole k8s family red on a day nobody
  # touched this repository. Checksummed: the Dockerfile already does exactly this
  # for the WinTUN driver, for exactly this reason, and kind was the one download
  # that escaped it. Retried: a bad minute on the network must not redden a good
  # commit, which is why go-mod-download.sh exists next door.
  KIND_VERSION=v0.33.0
  KIND_SHA256=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
  echo "=== install kind $KIND_VERSION ==="
  curl -fsSL --retry 3 --retry-connrefused --retry-delay 2 -o /tmp/kind \
    "https://github.com/kubernetes-sigs/kind/releases/download/${KIND_VERSION}/kind-linux-amd64"
  echo "$KIND_SHA256  /tmp/kind" | sha256sum -c - || {
    echo "::error::kind $KIND_VERSION does not match the digest this script pins. Either the download was" >&2
    echo "         corrupted, or the release was replaced upstream. Refusing to run it as root." >&2
    exit 1
}
sudo install -m 0755 /tmp/kind /usr/local/bin/kind
rm -f /tmp/kind
kind version

echo "=== create the kind cluster ==="
kind create cluster --config "$root/e2e/kind-config.yaml" --wait 120s

build_service_images
echo "=== load them into kind ==="
kind_load "${service_images[@]}"
# And the fixtures' Docker Hub images, which the workflow loaded on this runner
# from the Actions cache (e2e/images.txt): pulled by kind's own containerd they
# would each be one more anonymous Docker Hub pull, six clusters a run.
local fixtures
mapfile -t fixtures < <(bash "$root/scripts/ci/image-cache.sh" runtime "$root/e2e/images.txt")
kind_load "${fixtures[@]}"
}

if [ "${1:-}" = prepare ]; then
  prepare
  exit 0
fi
kind get clusters 2>/dev/null | grep -qx kind || prepare

require_agent_image
cd "$root/e2e"
echo "=== load the tested image into kind ==="
kind_load softwarity/plug:e2e

echo "=== deploy the agent (the PUBLISHED manifest, this commit's image) ==="
# This rewrite is the only thing standing between the three k8s legs and a run
# that proves nothing about the branch. Piping sed straight into kubectl could
# not say whether it had done anything: sed exits 0 when it substitutes nothing,
# and the manifest's own comment says both of these lines are meant to change one
# day (a pinned tag instead of a moving `latest`, IfNotPresent instead of
# Always). The day they did, the anchors would stop matching, kind would deploy
# the PUBLISHED image, and the nine k8s legs would report green on code that was
# never loaded into the cluster. So: substitute into a variable, then assert what
# came out, before anything reaches the API server.
manifest="$(sed -e 's|image: docker.io/softwarity/plug:latest|image: softwarity/plug:e2e|' \
                -e 's|imagePullPolicy: Always|imagePullPolicy: Never|' \
                "$root/deploy/plug-k8s.yaml")"

rewrite_failed=""
grep -qE '^[[:space:]]*image: softwarity/plug:e2e([[:space:]]|$)' <<<"$manifest" \
  || rewrite_failed="the branch image line 'image: softwarity/plug:e2e' is absent"
grep -qE '^[[:space:]]*imagePullPolicy: Never([[:space:]]|$)' <<<"$manifest" \
  || rewrite_failed="$rewrite_failed${rewrite_failed:+; }'imagePullPolicy: Never' is absent"
# Nothing may still point at a registry image: a second container, a renamed tag,
# a digest pin. Any surviving reference is an image kind would PULL.
leftover="$(grep -nE '^[[:space:]]*image:' <<<"$manifest" \
            | grep -vE '^[0-9]+:[[:space:]]*image: softwarity/plug:e2e([[:space:]]|$)' || true)"
[ -z "$leftover" ] \
  || rewrite_failed="$rewrite_failed${rewrite_failed:+; }unrewritten image reference(s): $(tr '\n' ' ' <<<"$leftover")"

if [ -n "$rewrite_failed" ]; then
  echo "::error::deploy/plug-k8s.yaml no longer matches what k8s-serve.sh rewrites ($rewrite_failed). Unfixed, the kind cluster would have deployed the PUBLISHED agent image instead of this commit, and the nine e2e-k8s legs would have gone green without ever running the branch. Realign the sed anchors in scripts/ci/k8s-serve.sh with the manifest." >&2
  exit 1
fi

printf '%s\n' "$manifest" | kubectl apply -f -

# The per-leg agents (one namespace each, see the fixtures for why) run under
# the SAME Role and RoleBinding as the published manifest, taken from it here
# rather than copied into the fixtures: the copies had drifted for eight
# releases (no endpointslices, no pods/exec, no persistentvolumeclaims), so the
# crash-test agents could not delete the orphaned EndpointSlice at park, which
# is the 2.12 to 2.20 bug the resilience cell exists to catch, and nothing
# noticed because nothing compared the two.
#
# yaml_docs_of_kind prints the documents of a multi-document YAML whose `kind:`
# is one of the alternatives given, separators included. The RBAC documents
# carry no namespace, exactly like the rest of the manifest, so `kubectl -n`
# decides where they land, and a RoleBinding subject of kind ServiceAccount
# with no namespace binds the SA of the binding's own namespace (that is how
# the manifest works in `default` just above, and in every user's namespace).
yaml_docs_of_kind() {
  awk -v want="(^|\n)kind: ($1)\n" '
    function flush() { if (doc ~ want) printf "---\n%s", doc; doc = "" }
    /^---[[:space:]]*$/ { flush(); next }
    { doc = doc $0 "\n" }
    END { flush() }' "$2"
}
adm_namespaces="plug-adm-linux plug-adm-mac plug-adm-win"
leg_namespaces="plug-prev-linux plug-prev-mac plug-prev-win plug-res-linux plug-res-mac plug-res-win $adm_namespaces"

echo "=== the agent's RBAC, from the published manifest, into every per-leg namespace ==="
rbac="$(yaml_docs_of_kind 'Role|RoleBinding' "$root/deploy/plug-k8s.yaml")"
# Asserted, not assumed, like the image rewrite above: an extraction that came
# back empty or partial would deploy agents with no grant at all, and the cells
# would fail far from here (or, worse, a renamed rule would quietly bring the
# drift back). Each rule the copies had lost is required by name.
rbac_missing=""
for needle in 'kind: Role' 'kind: RoleBinding' '"services"' '"endpoints"' '"endpointslices"' '"deployments"' '"pods"' '"pods/exec"' '"persistentvolumeclaims"' '"secrets"'; do
  grep -qF -- "$needle" <<<"$rbac" || rbac_missing="$rbac_missing${rbac_missing:+, }$needle"
done
if [ -n "$rbac_missing" ]; then
  echo "::error::the Role/RoleBinding extracted from deploy/plug-k8s.yaml lack: $rbac_missing. Either the manifest's RBAC moved (a ClusterRole, a renamed resource) or the extraction in scripts/ci/k8s-serve.sh no longer matches it; the per-leg agents would run with a grant that is not the published one." >&2
  exit 1
fi
# The namespaces first (they are declared in the fixtures), then the RBAC into
# each, then the fixtures themselves: the grant is in place before any agent
# pod boots, so what each one logs about its rights is what a user would see.
{ yaml_docs_of_kind Namespace "$root/e2e/k8s.prev-agents.yaml"
  yaml_docs_of_kind Namespace "$root/e2e/k8s.res-agents.yaml"
  yaml_docs_of_kind Namespace "$root/e2e/k8s.adm-agents.yaml"; } | kubectl apply -f -
for ns in $leg_namespaces; do
  printf '%s\n' "$rbac" | kubectl -n "$ns" apply -f -
done
# The agents that admit by approval also take the manifest's empty plug-members
# Secret, where they keep their members: the published file, not a copy, is
# what has to be enough. Asserted like the RBAC: an extraction that found no
# Secret would leave them refusing to start, far from the reason.
secret="$(yaml_docs_of_kind Secret "$root/deploy/plug-k8s.yaml")"
grep -qF 'name: plug-members' <<<"$secret" || {
  echo "::error::deploy/plug-k8s.yaml has no plug-members Secret any more (or the extraction in scripts/ci/k8s-serve.sh no longer finds it): the agents that admit by approval would not start." >&2
  exit 1
}
for ns in $adm_namespaces; do
  printf '%s\n' "$secret" | kubectl -n "$ns" apply -f -
done

# The update cells start from a PUBLISHED release, so this one is NOT rewritten
# to the branch image: it is pulled from the registry as the previous release,
# which is the whole point (an agent one release behind retargeting itself).
echo "=== deploy the per-leg previous-release agents (update cells) ==="
resolve_previous_release
envsubst '$PREV_RELEASE' < "$root/e2e/k8s.prev-agents.yaml" | kubectl apply -f -

echo "=== deploy the per-leg crash-test agents + chaos (resilience, lease) ==="
kubectl apply -f "$root/e2e/k8s.res-agents.yaml"

echo "=== deploy the per-leg agents that admit by approval (admission) ==="
kubectl apply -f "$root/e2e/k8s.adm-agents.yaml"

echo "=== deploy the services ==="
kubectl create configmap rabbitmq-config \
  --from-file=rabbitmq.conf=services/rabbitmq/rabbitmq.conf \
  --from-file=definitions.json=services/rabbitmq/definitions.json
# Only PLUG_CLUSTER_IDENT is substituted (an unrestricted envsubst would eat
# every $… in the probes' shell commands).
PLUG_CLUSTER_IDENT="${PLUG_CLUSTER_IDENT:-solo}" \
  envsubst '$PLUG_CLUSTER_IDENT' < k8s.cluster.yaml | kubectl apply -f -

echo "=== wait for every deployment ==="
# One rollout status per deployment, NOT `kubectl wait --all`, which checks
# sequentially: one stuck deployment eats the whole timeout and the rest get
# reported "timed out" unchecked (that red herring cost a run). On failure,
# dump what actually happened before dying: the runner (and the cluster's
# state) is gone right after.
failed=""
for d in $(kubectl get deploy -o name); do
  kubectl rollout status --timeout=180s "$d" || failed="$failed $d"
done
# The per-leg agents live in their own namespaces, which the loop above does not see.
for ns in $leg_namespaces; do
  kubectl -n "$ns" rollout status --timeout=180s deploy/plug || failed="$failed $ns/plug"
done
for ns in $adm_namespaces; do
  kubectl -n "$ns" rollout status --timeout=180s deploy/adm-echo || failed="$failed $ns/adm-echo"
done
kubectl get deploy,svc -o wide
if [ -n "$failed" ]; then
  echo "=== NOT READY:$failed, diagnostic dump ===" >&2
  kubectl get pods -o wide >&2
  for p in $(kubectl get pods --field-selector=status.phase!=Running -o name; \
             kubectl get pods -o json | jq -r '.items[] | select([.status.containerStatuses[]? | .ready] | all | not) | "pod/\(.metadata.name)"'); do
    # || true: a pod a running leg removes between the listing and here
    # (a session's plug pod) must not end the dump before the logs it is for.
    echo "--- describe $p ---" >&2; { kubectl describe "$p" || true; } | tail -25 >&2
    echo "--- logs $p ---" >&2; kubectl logs "$p" --tail=30 >&2 || true
  done
  exit 1
fi

echo "=== kubectl port-forward as a transport (the zero-exposed-port path) ==="
# The legs reach the agent through the NodePort; the OTHER documented way in,
# a port-forward riding the API server, gated by kubeconfig RBAC, is proven
# here on every push: the forwarded port must serve the agent's ssh contract.
kubectl port-forward svc/plug 2223:2222 >/dev/null 2>&1 &
pf=$!
ok=""
for _ in $(seq 1 15); do
  v="$(ssh -n -p 2223 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        -o LogLevel=ERROR -o BatchMode=yes -o ConnectTimeout=3 get@127.0.0.1 version 2>/dev/null || true)"
  [ -n "$v" ] && { echo "port-forward OK: agent answers through it (version: $v)"; ok=1; break; }
  sleep 2
done
kill "$pf" 2>/dev/null || true
[ -n "$ok" ] || { echo "agent did not answer through kubectl port-forward" >&2; exit 1; }

bash "$root/scripts/ci/idle-until-caller-done.sh"
