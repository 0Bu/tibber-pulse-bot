#!/usr/bin/env bash
# Outputs true only when both published platforms identify the release commit.
set -euo pipefail

image=$1
commit=$2
err=$(mktemp)
trap 'rm -f "$err"' EXIT
if configs=$(docker buildx imagetools inspect "$image" --format '{{json .Image}}' 2>"$err"); then
  if ! jq -es --arg sha "$commit" '
    length == 1 and (.[0] | [.["linux/amd64"], .["linux/arm64"]] |
      all(.[]; .config.Labels["org.opencontainers.image.revision"] == $sha))
  ' <<<"$configs" >/dev/null; then
    echo "$image exists but its platform revisions do not match $commit; refusing to overwrite it." >&2
    exit 1
  fi
  echo true
elif grep -Fxq "ERROR: $image: not found" "$err"; then
  echo false
else
  cat "$err" >&2
  exit 1
fi
