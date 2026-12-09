#!/usr/bin/env bash
# Print the confirmed remote release tag, or nothing if a newer commit already has one.
set -euo pipefail

commit=$(git rev-parse --verify --end-of-options "$1^{commit}")
first_release_tag() {
  git tag --sort=-v:refname "$@" |
    awk '/^v[0-9]+\.[0-9]+\.[0-9]+$/ && !tag {tag=$0} END {print tag}'
}

tag=$(first_release_tag --points-at "$commit")
if [[ -z "$tag" ]]; then
  latest=$(first_release_tag)
  tag=v0.1.0
  if [[ -n "$latest" ]]; then
    latest_commit=$(git rev-parse --verify "refs/tags/$latest^{commit}")
    if git merge-base --is-ancestor "$commit" "$latest_commit"; then
      echo "Skipping superseded commit $commit; $latest already includes it." >&2
      exit 0
    fi
    if ! git merge-base --is-ancestor "$latest_commit" "$commit"; then
      echo "Cannot release $commit: it does not descend from $latest ($latest_commit)." >&2
      exit 1
    fi
    IFS=. read -r major minor patch <<< "${latest#v}"
    tag="v${major}.${minor}.$((10#$patch + 1))"
  fi
  git tag "$tag" "$commit"
  git push origin "refs/tags/$tag" >&2
fi

# An existing tag can belong to a prior attempt that failed before dispatch.
git fetch --no-tags origin "refs/tags/$tag" >&2
test "$(git rev-parse 'FETCH_HEAD^{commit}')" = "$commit"
printf '%s\n' "$tag"
