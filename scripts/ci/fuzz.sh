#!/usr/bin/env bash
# fuzz.sh [<time per target>] - every Fuzz target of the two modules, given to
# Go's fuzzing engine one at a time (it takes one target per run).
#
# The targets are the parsers of what the OTHER side sends: an agent's answers
# on the CLI, a client's hello on the agent (cli/fuzz_test.go,
# agent/fuzz_test.go). Their seeds run as ordinary tests on every `go test`;
# this is the engine looking for an input nobody wrote down. A finding fails
# here and prints the input, which Go writes under the package's
# testdata/fuzz and names without showing: commit that file with the fix and
# the input is a test from then on.
#
# The targets are listed from the sources, package by package, so one added
# later runs here without being named anywhere, in whichever package of the
# two modules it lives; a module left with none is said rather than skipped.
set -euo pipefail

per="${1:-20s}"
root="$(cd "$(dirname "$0")/../.." && pwd)"
for mod in cli agent; do
  cd "$root/$mod"
  ran=0
  # Every directory holding a test file with a Fuzz function. `|| true`: grep
  # finding nothing is the case reported below, not an error of this script.
  dirs="$( { grep -l -r --include='*_test.go' -E '^func Fuzz[A-Za-z0-9_]*\(' . || true; } | xargs -n1 dirname 2>/dev/null | sort -u)"
  for dir in $dirs; do
    targets="$( { grep -h -o -E '^func Fuzz[A-Za-z0-9_]*' "$dir"/*_test.go || true; } | sed 's/^func //' | sort -u)"
    for t in $targets; do
      echo "=== $mod/${dir#./} $t ($per)"
      if ! go test -run '^$' -fuzz "^$t\$" -fuzztime "$per" "$dir"; then
        # Go names the file it wrote and the runner takes it away with it:
        # print it, so the input can be committed from the log.
        for f in "$dir/testdata/fuzz/$t"/*; do
          [ -f "$f" ] || continue
          echo "--- $mod/${f#./} (commit this file with the fix) ---"
          cat "$f"
        done
        exit 1
      fi
      ran=$((ran + 1))
    done
  done
  if [ "$ran" -eq 0 ]; then
    echo "no fuzz target in $mod: nothing here would have been fuzzed" >&2
    exit 1
  fi
done
