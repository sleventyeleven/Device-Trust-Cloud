#!/usr/bin/env bash
# Refresh the base-image digests in the Dockerfiles next to this script.
#
# Every FROM line is "FROM name:tag@sha256:<digest>": the tag says what it is for
# whoever reads it, the digest is what a build gets. This script looks each tag up
# in its registry and reports whether the digest is still the one in the file.
# With --write it rewrites the lines. Nothing is built or pushed, and a changed
# digest is a different image: rebuild, scan and test before you use it (see
# README.md in this directory).
#
# To move to a new version (nginx 1.30 to 1.31, say), edit the tag in the
# Dockerfile first; this script then resolves the new tag and fills in the digest.
#
#   images/pin-base-images.sh           report only
#   images/pin-base-images.sh --write   update the files
#
# Needs: docker with buildx.

set -euo pipefail

write=0
case "${1:-}" in
  "") ;;
  --write) write=1 ;;
  -h|--help) sed -n '2,19p' "$0"; exit 0 ;;
  *) echo "unknown option: $1" >&2; exit 2 ;;
esac

command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
cd "$(dirname "$0")"

status=0
for df in */Dockerfile; do
  while IFS= read -r line; do
    # FROM [--platform=...] name:tag[@sha256:digest] [AS stage]
    [[ $line =~ ^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?([^[:space:]@]+)(@sha256:[0-9a-f]+)?([[:space:]]+AS[[:space:]]+[^[:space:]]+)?[[:space:]]*$ ]] || continue
    ref=${BASH_REMATCH[2]}; old=${BASH_REMATCH[3]#@}
    [[ $ref == *:* ]] || { echo "$df: $ref has no tag to resolve" >&2; status=1; continue; }
    new=$(docker buildx imagetools inspect "$ref" 2>/dev/null | awk '/^Digest:/{print $2; exit}')
    [ -n "$new" ] || { echo "$df: could not resolve $ref" >&2; status=1; continue; }
    if [ "$new" = "$old" ]; then
      echo "$df: $ref is current ($new)"
    else
      echo "$df: $ref ${old:-(not pinned)} -> $new"
      if [ "$write" = 1 ]; then
        sed -i -E "s#^(FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?)${ref//./\\.}(@sha256:[0-9a-f]+)?([[:space:]]|\$)#\1${ref}@${new}\4#" "$df"
      else
        status=3
      fi
    fi
  done < "$df"
done

[ "$status" = 3 ] && echo "Digests differ. Run with --write to update the files, then rebuild, scan and test."
exit $status
