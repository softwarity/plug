#!/usr/bin/env bash
# kind, for the jobs that run a Kubernetes cluster on a Linux amd64 runner
# (k8s-serve.sh, standin.sh). Does nothing where the pinned version is there.
#
# Pinned, checksummed and retried, because this binary is written as ROOT into
# /usr/local/bin and then run, on the critical path of every Kubernetes job.
#
# Pinned: `latest` meant an upstream release could change what kind-config.yaml
# means, or what --wait does, and turn the whole k8s family red on a day nobody
# touched this repository. Checksummed: the Dockerfile already does exactly this
# for the WinTUN driver, for exactly this reason, and kind was the one download
# that escaped it. Retried: a bad minute on the network must not redden a good
# commit, which is why go-mod-download.sh exists next door.
set -euo pipefail
KIND_VERSION=v0.33.0
KIND_SHA256=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
case "$(kind version 2>/dev/null || true)" in *"$KIND_VERSION "*) kind version; exit 0 ;; esac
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
