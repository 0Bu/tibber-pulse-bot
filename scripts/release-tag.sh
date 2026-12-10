#!/usr/bin/env bash
# Print a confirmed remote tag when this tested commit needs a Docker dispatch.
set -euo pipefail

commit=$(git rev-parse --verify --end-of-options "$1^{commit}")
compare_inputs="$(dirname "$0")/release-inputs-changed.sh"
first_release_tag() {
  git tag --sort=-v:refname "$@" |
    awk '/^v[0-9]+\.[0-9]+\.[0-9]+$/ && !tag {tag=$0} END {print tag}'
}

tag=$(first_release_tag --points-at "$commit")
if [[ -z "$tag" ]]; then
  latest=$(first_release_tag)
  baseline=0000000000000000000000000000000000000000
  tag=v0.1.0
  if [[ -n "$latest" ]]; then
    baseline=$(git rev-parse --verify "refs/tags/$latest^{commit}")
    if git merge-base --is-ancestor "$commit" "$baseline"; then
      echo "Skipping superseded commit $commit; $latest already includes it." >&2
      exit 0
    fi
    if ! git merge-base --is-ancestor "$baseline" "$commit"; then
      echo "Cannot release $commit: it does not descend from $latest ($baseline)." >&2
      exit 1
    fi
    IFS=. read -r major minor patch <<< "${latest#v}"
    tag="v${major}.${minor}.$((10#$patch + 1))"
  fi
  # Earlier pushes may have failed their checks or released while this run waited.
  changed=$("$compare_inputs" "$baseline" "$commit")
  if [[ "$changed" == false ]]; then
    echo "No unpublished image changes at $commit." >&2
    exit 0
  fi
  # A newer main run can revert an unreleased change and require no tag of its own.
  # Read the branch itself: a checkout for a delayed run may pin origin/main to the event SHA.
  git fetch --no-tags origin refs/heads/main >&2
  main=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
  if ! git merge-base --is-ancestor "$commit" "$main"; then
    echo "Cannot release $commit: it is outside the current main history." >&2
    exit 1
  fi
  if [[ "$commit" != "$main" ]]; then
    changed=$("$compare_inputs" "$baseline" "$commit" "$main")
    if [[ "$changed" == false ]]; then
      echo "Skipping $commit: main has restored the released image inputs." >&2
      exit 0
    fi
  fi
  git push origin "$commit:refs/tags/$tag" >&2
fi

# An existing tag can belong to a prior attempt that failed before dispatch.
git fetch --no-tags origin "refs/tags/$tag:refs/tags/$tag" >&2
test "$(git rev-parse 'FETCH_HEAD^{commit}')" = "$commit"
printf '%s\n' "$tag"
