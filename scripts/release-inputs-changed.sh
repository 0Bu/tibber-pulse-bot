#!/usr/bin/env bash
# Compare image inputs, optionally checking whether later main commits restored the baseline.
set -euo pipefail

before=$1
after=$2
if [[ "$before" =~ ^0{40}$ ]]; then
  before=$(git hash-object -w -t tree --stdin </dev/null)
fi

inputs=('*.go' ':(exclude)*_test.go' ':(exclude)cmd/sml-inspect/**'
        go.mod go.sum Dockerfile .dockerignore)
later=
if [[ $# -eq 3 ]]; then
  # A revert on a feature branch may never have reached main. Only inspect
  # main snapshots that changed image inputs since the tested commit.
  later=$(git rev-list --first-parent --ancestry-path "$after..$3" -- "${inputs[@]}")
fi
for revision in "$after" $later; do
  if git diff --quiet --no-ext-diff --no-renames "$before" "$revision" -- "${inputs[@]}"; then
    echo false
    exit 0
  else
    rc=$?
    [[ $rc -eq 1 ]] || exit "$rc"
  fi
done
echo true
