#!/usr/bin/env bash
# name-release.sh <image> <version> <minor> <major> <digest> <hosted-digest>
# name-release.sh --commands <image> <version> <minor> <major> <digest> <hosted-digest>
#
# Puts a release's names on the two images it built. The images are in the
# registry already, by digest, checked and signed; a name is a pointer put on
# a digest, so this copies nothing and can be done again as it is.
#
# It runs PAST the point of no return (the version commit and the tag are on
# main), so nothing here gives up on a registry's bad minute: putting the
# names AND reading them back is one attempt, asked again up to five times.
# A name must be the digest that was built: the signature is on the digest, so
# a name on anything else is unsigned. The versioned names are new, so what
# the registry answers for them cannot be an older image; they are the ones
# read back.
#
# --commands prints the two commands instead of running them: what a person
# types to finish a release this could not name.
#
# NAME_RETRY_STEP is the seconds added to the wait after each refusal (10:
# 10+20+30+40s in all, inside the five minutes a cancelled job is given).
set -euo pipefail

print_only=""
if [ "${1:-}" = "--commands" ]; then print_only=1; shift; fi
[ "$#" -eq 6 ] || { echo "usage: name-release.sh [--commands] <image> <version> <minor> <major> <digest> <hosted-digest>" >&2; exit 2; }
image="$1" version="$2" minor="$3" major="$4" std="$5" hosted="$6"
for d in "$std" "$hosted"; do
  case "$d" in
    sha256:????????????????????????????????????????????????????????????????) ;;
    *) echo "::error::'$d' is not an image digest: the build did not say what it pushed, and nothing can be named" >&2; exit 2 ;;
  esac
done
step="${NAME_RETRY_STEP:-10}"

std_cmd=(docker buildx imagetools create -t "$image:$version" -t "$image:$minor" -t "$image:$major" -t "$image:latest" -t "$image:main" "$image@$std")
hosted_cmd=(docker buildx imagetools create -t "$image:$version-hosted" -t "$image:$minor-hosted" -t "$image:$major-hosted" -t "$image:hosted" -t "$image:main-hosted" "$image@$hosted")

if [ -n "$print_only" ]; then
  echo "${std_cmd[*]}"
  echo "${hosted_cmd[*]}"
  exit 0
fi

# What a versioned name points at, asked of the registry itself (the default
# builder: the one the job builds with reads Docker Hub through a mirror).
named_as_built() {
  local pair name want got
  for pair in "$version=$std" "$version-hosted=$hosted"; do
    name=${pair%%=*}; want=${pair#*=}
    got=$(docker buildx imagetools inspect --builder default "$image:$name" --format '{{.Manifest.Digest}}') || return 1
    if [ "$got" != "$want" ]; then
      echo "$image:$name is $got, the release built $want"
      return 1
    fi
  done
}

for attempt in 1 2 3 4 5; do
  if "${std_cmd[@]}" && "${hosted_cmd[@]}" && named_as_built; then
    echo "named: $image:$version and $image:$version-hosted, with their x.y, x and moving names"
    exit 0
  fi
  [ "$attempt" -lt 5 ] || break
  echo "the names are not all there (attempt $attempt of 5), asking again in $((attempt * step))s"
  sleep $((attempt * step))
done
echo "::error::v$version is tagged on main and its images are not named as built. Nothing else was announced. Finish it by hand, logged in to Docker Hub:"
echo "         ${std_cmd[*]}"
echo "         ${hosted_cmd[*]}"
echo "         then create the GitHub Release for v$version from its section of RELEASE_NOTES.md."
exit 1
