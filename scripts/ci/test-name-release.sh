#!/usr/bin/env bash
# The naming of a release, run against a registry that is a script: the step
# it tests runs once per release, past the point where a release can be taken
# back, and is otherwise only ever run for real.
#
#   test-name-release.sh
#
# A fake `docker` stands in front of the real one. It keeps the names it was
# asked to put in a file, refuses as many times as FAKE_REFUSALS says, and
# answers an inspect with what it holds (or with FAKE_STALE for the first
# FAKE_STALE_READS reads, a registry that has not caught up yet).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
cat > "$work/bin/docker" <<'FAKE'
#!/usr/bin/env bash
set -u
state="$FAKE_STATE"
echo "$*" >> "$state/calls"
[ "${1:-} ${2:-}" = "buildx imagetools" ] || { echo "fake docker: unexpected $*" >&2; exit 64; }
shift 2
case "$1" in
  create)
    n=$(cat "$state/refusals" 2>/dev/null || echo 0)
    if [ "$n" -gt 0 ]; then echo $((n - 1)) > "$state/refusals"; echo "ERROR: 503 from the registry" >&2; exit 1; fi
    shift
    tags=""
    while [ "$#" -gt 1 ]; do [ "$1" = "-t" ] && { tags="$tags $2"; shift 2; continue; }; shift; done
    digest="${1#*@}"
    for t in $tags; do echo "$t $digest" >> "$state/names"; done
    ;;
  inspect)
    shift
    ref=""
    while [ "$#" -gt 0 ]; do
      case "$1" in --builder|--format) shift 2 ;; *) ref="$1"; shift ;; esac
    done
    s=$(cat "$state/stale" 2>/dev/null || echo 0)
    if [ "$s" -gt 0 ]; then echo $((s - 1)) > "$state/stale"; echo "$FAKE_STALE"; exit 0; fi
    got=$(awk -v r="$ref" '$1 == r { d = $2 } END { print d }' "$state/names" 2>/dev/null)
    [ -n "$got" ] || { echo "ERROR: $ref: not found" >&2; exit 1; }
    echo "$got"
    ;;
  *) echo "fake docker: unexpected imagetools $*" >&2; exit 64 ;;
esac
FAKE
chmod +x "$work/bin/docker"

IMAGE=softwarity/plug
STD=sha256:1111111111111111111111111111111111111111111111111111111111111111
HOSTED=sha256:2222222222222222222222222222222222222222222222222222222222222222
OLD=sha256:9999999999999999999999999999999999999999999999999999999999999999
fails=0
fail() { echo "FAIL - $1"; fails=$((fails + 1)); }

# run <case> <refusals> <stale reads> -> rc in $rc, output in $out, state in $state
run() {
  state="$work/$1"; mkdir -p "$state"
  echo "$2" > "$state/refusals"; echo "$3" > "$state/stale"; : > "$state/names"; : > "$state/calls"
  rc=0
  out="$(PATH="$work/bin:$PATH" FAKE_STATE="$state" FAKE_STALE="$OLD" NAME_RETRY_STEP=0 \
    bash "$here/name-release.sh" "$IMAGE" 3.2.0 3.2 3 "$STD" "$HOSTED" 2>&1)" || rc=$?
}
names() { sort -u "$state/names" | tr '\n' ';'; }
all_names="softwarity/plug:3 $STD;softwarity/plug:3-hosted $HOSTED;softwarity/plug:3.2 $STD;softwarity/plug:3.2-hosted $HOSTED;softwarity/plug:3.2.0 $STD;softwarity/plug:3.2.0-hosted $HOSTED;softwarity/plug:hosted $HOSTED;softwarity/plug:latest $STD;softwarity/plug:main $STD;softwarity/plug:main-hosted $HOSTED;"

run plain 0 0
[ "$rc" = 0 ] || fail "a registry that answers: exit $rc: $out"
[ "$(names)" = "$all_names" ] || fail "the ten names, each on its image: $(names)"
[ "$(grep -c ' create ' "$state/calls")" = 2 ] || fail "named in $(grep -c ' create ' "$state/calls") create(s), want one per image"
grep ' inspect ' "$state/calls" | grep -v -- '--builder default' >/dev/null && fail "a name was read back through the build's own builder, which reads Docker Hub through a mirror"

run refused 3 0
[ "$rc" = 0 ] || fail "a registry that refuses three times then answers: exit $rc: $out"
[ "$(names)" = "$all_names" ] || fail "after three refusals, the names: $(names)"
printf '%s' "$out" | grep -q "attempt 3 of 5" || fail "the refusals were not said: $out"

run stale 0 2
[ "$rc" = 0 ] || fail "a registry that answers an older image twice, then the right one: exit $rc: $out"
printf '%s' "$out" | grep -q "is $OLD, the release built" || fail "the older answer was not said: $out"

run down 99 0
[ "$rc" = 1 ] || fail "a registry that never answers: exit $rc, want 1"
printf '%s' "$out" | grep -q "tagged on main" || fail "the stop does not say the tag is there: $out"
printf '%s' "$out" | grep -qF "docker buildx imagetools create -t softwarity/plug:3.2.0 " || fail "the stop does not give the command to finish by hand: $out"
printf '%s' "$out" | grep -qF "softwarity/plug@$HOSTED" || fail "the stop does not give the hosted command: $out"
[ "$(grep -c ' create ' "$state/calls")" = 5 ] || fail "asked $(grep -c ' create ' "$state/calls") time(s), want five"
printf '%s' "$out" | grep -q "attempt 5 of 5" && fail "a wait was announced after the last attempt: $out"

run wrong 0 99
[ "$rc" = 1 ] || fail "names that never read back as the image built: exit $rc, want 1"

rc=0; out="$(bash "$here/name-release.sh" "$IMAGE" 3.2.0 3.2 3 "" "$HOSTED" 2>&1)" || rc=$?
[ "$rc" = 2 ] || fail "an empty digest: exit $rc, want 2 (nothing can be named)"
rc=0; out="$(bash "$here/name-release.sh" --commands "$IMAGE" 3.2.0 3.2 3 "$STD" "$HOSTED" 2>&1)" || rc=$?
[ "$rc" = 0 ] && [ "$(printf '%s\n' "$out" | wc -l | tr -d ' ')" = 2 ] && printf '%s' "$out" | grep -qF "softwarity/plug@$STD" || fail "--commands: exit $rc: $out"

if [ "$fails" -gt 0 ]; then
  echo "$fails failure(s)"; exit 1
fi
echo "name-release.sh: named on a registry that answers, after refusals, after a stale read; stopped with the commands on one that never does"
