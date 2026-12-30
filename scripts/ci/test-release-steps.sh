#!/usr/bin/env bash
# The git steps of the release job, run AS THEY ARE WRITTEN in ci.yml, against
# a remote that is a directory.
#
# That job publishes: it runs for real only when a release is approved, so a
# mistake in the order it was given (images by digest, then the version commit
# and its tag in one push, then the names) would be found by the release that
# hits it, past the point of no return. The naming has its own test
# (test-name-release.sh, a registry that is a script). This one takes the four
# steps that decide whether a release may start, which version it is, whether
# main and the tag move together, and whether the tag reached the remote: it
# reads each step's script out of the workflow by its name, and runs it the way
# the runner does (bash -eo pipefail, the step's env, GITHUB_OUTPUT) in a clone
# of a repository made for the occasion.
#
# Nothing is copied here: a step edited in ci.yml is the step this runs. A step
# renamed, or one that starts reading a workflow expression inside its script,
# or one given a variable this test does not pass, fails here by name.
#
#   bash scripts/ci/test-release-steps.sh
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL - $*" >&2; exit 1; }

python3 - "$root/.github/workflows/ci.yml" "$work/steps" <<'PY'
import os, sys, yaml
wf = yaml.safe_load(open(sys.argv[1], encoding="utf-8"))
want = {
    "main":   ("main is still the tested commit", ["TESTED"]),
    "next":   ("Next version", ["BUMP"]),
    "push":   ("Push the version commit and the tag, together", ["TAG", "VERSION"]),
    "tagged": ("Is the tag on main?", ["TAG"]),
}
steps = None
for job in wf["jobs"].values():
    named = {s.get("name"): s for s in job.get("steps", []) if s.get("name")}
    if want["push"][0] in named:
        steps = named
if steps is None:
    sys.exit("ci.yml has no job with a step named %r: the release job is not where this test looks" % want["push"][0])
os.makedirs(sys.argv[2])
for key, (name, env) in want.items():
    s = steps.get(name)
    if s is None or "run" not in s:
        sys.exit("the release job has no step named %r with a script" % name)
    if "${{" in s["run"]:
        sys.exit("the step %r reads a workflow expression inside its script: hand it over through env, where this test can give it" % name)
    got = sorted((s.get("env") or {}).keys())
    if got != env:
        sys.exit("the step %r takes %s from its env and this test gives it %s: say here what the new one is" % (name, got, env))
    with open(os.path.join(sys.argv[2], key + ".sh"), "w", encoding="utf-8") as f:
        f.write(s["run"])
PY

# The steps wait between two questions to a remote that does not answer: not here.
mkdir "$work/bin"
printf '#!/bin/sh\nexit 0\n' > "$work/bin/sleep"
chmod +x "$work/bin/sleep"

# step <key> [VAR=value ...]: the step's script as the runner runs it, in
# $clone. Leaves its exit status in $rc, what it printed in $out, and what it
# wrote to GITHUB_OUTPUT readable through output.
step() {
  local key="$1"; shift
  : > "$work/output"
  rc=0; runs=$((runs + 1))
  out="$(cd "$clone" && env PATH="$work/bin:$PATH" GITHUB_OUTPUT="$work/output" "$@" bash --noprofile --norc -eo pipefail "$work/steps/$key.sh" 2>&1)" || rc=$?
}
runs=0
output() { sed -n "s/^$1=//p" "$work/output" | tail -1; }

# The repository: a bare remote with main and a history of versions, the order
# of which a sort by text gets wrong (3.10.0 after 3.9.0, not before 3.2.0).
remote="$work/origin.git"
git init -q --bare "$remote"
g() { git -c user.name=tester -c user.email=tester@example.invalid -c commit.gpgsign=false -c tag.gpgsign=false -c init.defaultBranch=main "$@"; }
g init -q "$work/seed"
(
  cd "$work/seed"
  g checkout -q -b main 2>/dev/null || true
  echo "## NEXT RELEASE" > RELEASE_NOTES.md; echo code > main.go
  g add . && g commit -q -m "first"
  for v in 3.1.1 3.2.0 3.9.0 3.10.0; do
    echo "$v" >> history; g add . && g commit -q -m "$v [skip ci]"; g tag "v$v"
  done
  echo more > main.go; g add . && g commit -q -m "work after 3.10.0"
  g remote add origin "$remote"
  g push -q origin main --tags
)
git --git-dir="$remote" symbolic-ref HEAD refs/heads/main
clone="$work/clone"
fresh() { # a checkout of main with its tags, as the job's is
  rm -rf "$clone"
  git clone -q "$remote" "$clone"
  git -C "$clone" config user.name "release-app[bot]"
  git -C "$clone" config user.email "1+release-app[bot]@users.noreply.github.com"
  git -C "$clone" config commit.gpgsign false
  git -C "$clone" config tag.gpgsign false
}
elsewhere() { # somebody else pushes to main: elsewhere <file> [<file>...]
  rm -rf "$work/other"; git clone -q "$remote" "$work/other"
  ( cd "$work/other"; for f in "$@"; do echo "moved $RANDOM" >> "$f"; done; g add . && g commit -q -m "pushed without this job"; g push -q origin main )
}
remote_main() { git --git-dir="$remote" rev-parse refs/heads/main; }
remote_tag()  { git --git-dir="$remote" rev-parse -q --verify "refs/tags/$1^{commit}" 2>/dev/null || true; }

# ---- main is still the tested commit ---------------------------------------
fresh; tested="$(git -C "$clone" rev-parse HEAD)"
step main TESTED="$tested"
[ "$rc" = 0 ] && [ "$(output sha)" = "$tested" ] || fail "main at the tested commit: exit $rc, sha '$(output sha)', want 0 and $tested: $out"

elsewhere RELEASE_NOTES.md; fresh; head="$(git -C "$clone" rev-parse HEAD)"
step main TESTED="$tested"
[ "$rc" = 0 ] && [ "$(output sha)" = "$head" ] || fail "main moved by release notes alone: exit $rc, sha '$(output sha)', want 0 and the new head $head: $out"
printf '%s' "$out" | grep -qF "by release notes only" || fail "main moved by release notes alone, and the step does not say so: $out"

elsewhere RELEASE_NOTES.md main.go; fresh
step main TESTED="$tested"
[ "$rc" != 0 ] || fail "main moved by release notes AND code since the tested commit, and the release starts: $out"
printf '%s' "$out" | grep -qF "main.go" || fail "main moved by code, and the refusal does not name the file: $out"
[ -z "$(output sha)" ] || fail "a refused release still names a commit to release: $(output sha)"

git -C "$clone" tag v9.9.9
step main TESTED="$(git -C "$clone" rev-parse HEAD)"
[ "$rc" != 0 ] || fail "main carries a version tag at its head, a release that went past its push, and the job starts another: $out"
printf '%s' "$out" | grep -qF "v9.9.9" || fail "the refusal does not name the version already tagged: $out"

# ---- Next version -----------------------------------------------------------
fresh
for want in "patch 3.10.1 3.10 3" "minor 3.11.0 3.11 3" "major 4.0.0 4.0 4"; do
  set -- $want
  step next BUMP="$1"
  [ "$rc" = 0 ] && [ "$(output version)" = "$2" ] && [ "$(output minor)" = "$3" ] && [ "$(output major)" = "$4" ] \
    || fail "a $1 release after 3.10.0 is '$(output version)' (minor '$(output minor)', major '$(output major)'), want $2, $3, $4: $out"
done
git -C "$clone" tag -l 'v*' | xargs git -C "$clone" tag -d >/dev/null
step next BUMP=patch
[ "$rc" = 0 ] && [ "$(output version)" = "0.0.1" ] || fail "the first release of a repository with no tag is '$(output version)', want 0.0.1: $out"

# ---- Push the version commit and the tag, together ---------------------------
# What release-flow leaves in the checkout: the notes under their version, in a
# commit of its own, and the tag, neither of them pushed.
flow() { ( cd "$clone"; echo "## $1" >> RELEASE_NOTES.md; git add . && git commit -q -m "release-flow's commit" && git tag "v$1" ); }

fresh; flow 3.10.1
step push VERSION=3.10.1 TAG=v3.10.2
[ "$rc" != 0 ] || fail "the images say 3.10.1, release-flow tagged v3.10.2, and the push went: $out"
[ -z "$(remote_tag v3.10.2)" ] || fail "a tag that disagrees with the images reached the remote"

# main moved on the remote since the checkout: NEITHER the commit NOR the tag.
fresh; flow 3.10.1
elsewhere main.go; moved="$(remote_main)"
step push VERSION=3.10.1 TAG=v3.10.1
[ "$rc" != 0 ] || fail "main moved since the checkout and the push went: $out"
[ "$(remote_main)" = "$moved" ] || fail "a refused push changed main on the remote"
[ -z "$(remote_tag v3.10.1)" ] || fail "main refused the version commit and the tag went all the same: a version tagged on a commit main does not have"
step tagged TAG=v3.10.1
[ "$rc" = 0 ] && [ "$(output pushed)" = "false" ] || fail "the tag is not on the remote and 'Is the tag on main?' answers '$(output pushed)' (exit $rc): $out"

# The ordinary release: both, in one push.
fresh; flow 3.10.1
step push VERSION=3.10.1 TAG=v3.10.1
[ "$rc" = 0 ] || fail "the version commit and its tag were not pushed (exit $rc): $out"
local_head="$(git -C "$clone" rev-parse HEAD)"
[ "$(remote_main)" = "$local_head" ] || fail "main on the remote is not the version commit"
[ "$(remote_tag v3.10.1)" = "$local_head" ] || fail "the tag on the remote is not on the version commit: '$(remote_tag v3.10.1)' against $local_head"
[ "$(git -C "$clone" log -1 --format=%s)" = "3.10.1 [skip ci]" ] || fail "the version commit is named '$(git -C "$clone" log -1 --format=%s)', want '3.10.1 [skip ci]': without the marker its push starts a pipeline that cancels this job"
[ "$(git -C "$clone" log -1 --format=%an)" = "release-app[bot]" ] || fail "the version commit is authored by '$(git -C "$clone" log -1 --format=%an)', not by the App the job commits as"
step tagged TAG=v3.10.1
[ "$rc" = 0 ] && [ "$(output pushed)" = "true" ] || fail "the tag is on the remote at the version commit and 'Is the tag on main?' answers '$(output pushed)' (exit $rc): $out"

# The job run again from here would cut 3.10.2 from nothing: it refuses.
fresh
step main TESTED="$(git -C "$clone" rev-parse HEAD)"
[ "$rc" != 0 ] || fail "main is at the version commit of 3.10.1 and the job starts again: $out"
printf '%s' "$out" | grep -qF "v3.10.1" || fail "the refusal of a second run does not name v3.10.1: $out"

# ---- Is the tag on main? ------------------------------------------------------
# A tag of that name on the remote, on ANOTHER commit than the one this job made.
fresh; flow 3.10.2
( cd "$work/other" 2>/dev/null || git clone -q "$remote" "$work/other"; cd "$work/other"; g pull -q origin main; g tag v3.10.2 HEAD~1; g push -q origin v3.10.2 )
step tagged TAG=v3.10.2
[ "$rc" = 0 ] && [ "$(output pushed)" = "false" ] || fail "the remote has v3.10.2 on another commit than this job's and the answer is '$(output pushed)': the names would go on images that are not that tag's"

# A remote that does not answer: not pushed, said, and the job goes on to say where it stands.
fresh; flow 3.10.3
git -C "$clone" remote set-url origin "$work/no-such-remote.git"
step tagged TAG=v3.10.3
[ "$rc" = 0 ] && [ "$(output pushed)" = "false" ] || fail "the remote does not answer and 'Is the tag on main?' ends with exit $rc and '$(output pushed)': $out"

echo "the release job's git steps hold, as written: 4 steps, $runs runs"
