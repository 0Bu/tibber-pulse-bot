#!/usr/bin/env bash
# Compare the whole push, including removed inputs. An error must stop the release.
set -euo pipefail

before=$1
after=$2
if [[ "$before" =~ ^0{40}$ ]]; then
  before=$(git hash-object -w -t tree --stdin </dev/null)
fi

if git diff --quiet --no-ext-diff --no-renames "$before" "$after" -- \
    '*.go' ':(exclude)*_test.go' ':(exclude)cmd/sml-inspect/**' \
    go.mod go.sum Dockerfile .dockerignore; then
  echo false
else
  rc=$?
  [[ $rc -eq 1 ]] || exit "$rc"
  echo true
fi
