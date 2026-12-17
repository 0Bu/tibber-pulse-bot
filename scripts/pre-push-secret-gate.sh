#!/usr/bin/env bash
# Git supplies the actual pushed objects; the checked-out index may belong
# to an unrelated branch. Every outgoing commit must pass, including roots
# and changes introduced while resolving a merge.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null)" || exit 2
cd "$REPO_ROOT" || exit 2
tmp=$(mktemp -d) || exit 2
trap 'rm -rf "$tmp"' EXIT

IS_TOOLCALL=0
fail() {
  echo "BLOCKED (secret gate): $1" >&2
  echo "See AGENTS.md > Security; remove sensitive material from outgoing commits before pushing." >&2
  if [ "$IS_TOOLCALL" -eq 1 ]; then
    jq -cn --arg reason "BLOCKED (secret gate): $1" '{decision:"deny",reason:$reason}'
  fi
  exit 2
}

check_paths() {
  local path
  while IFS= read -r -d '' path; do
    case "${path##*/}" in
      .env.example) ;;
      .env|.env.*) fail "forbidden env file: $path" ;;
      *.pem|*.key) fail "key file requires removal: $path" ;;
    esac
  done < "$1"
}

# Added lines of a git patch. Only the file header (between "diff --git" and the
# first hunk) is skipped, so added lines that themselves start with "+" count.
added_lines() {
  awk '/^diff --git /{h=1; next} /^@@/{h=0; next} !h && /^\+/{print substr($0, 2)}' "$1"
}

# grep -a throughout: GNU grep stops printing matches once it decides a patch
# is binary (a NUL past git's 8000-byte probe, invalid UTF-8 in the locale).
# Leading "+" is allowed so an added line that itself starts with "+" (e.g. a
# committed patch) is still checked.
check_content() {
  local added="$tmp/added-lines" assignment='^[+[:space:]]*(export[[:space:]]+)?(TIBBER_PULSE_PASSWORD|MQTT_PASSWORD|pulse[._]?password|password)[[:space:]]*[:=][[:space:]]*'
  added_lines "$1" > "$added"
  if grep -aqE '^[+[:space:]]*-----BEGIN[ A-Z0-9_-]*PRIVATE KEY-----' "$added"; then
    fail "private key block detected (content redacted)"
  fi
  if grep -aiE "$assignment" "$added" \
    | grep -aviE "${assignment}$" \
    | grep -aviE "${assignment}((\"\"|''|null|~)|[\"']?(changeme|change-me|example|dummy|dummy1234|dummy-9char|placeholder|your[-_]password|replace[-_]me|xxxx(-xxxx)?|<[^>]*>)[\"']?)[[:space:]]*(#.*)?$" \
    | grep -aviE "${assignment}"'"?(\$\{.*\}|\$\(.*\)|\$[A-Za-z_][A-Za-z0-9_]*)"?[[:space:]]*(#.*)?$' \
    > "$tmp/password-hits"; then
    fail "credential assignment detected (values redacted)"
  fi
}

check_tree() {
  git ls-tree -r -z --name-only "$1" > "$tmp/paths" || fail "cannot inspect tree $1"
  check_paths "$tmp/paths"
}

check_commit() {
  check_tree "$1"
  git diff-tree --root -m --no-renames -p "$1" > "$tmp/patch" || fail "cannot inspect commit $1"
  check_content "$tmp/patch"
}

check_hygiene() {
  local result rc
  result=$("$SCRIPT_DIR/check-pr-hygiene.sh" --text "$tmp/text" --diff "$tmp/diff" 2>&1)
  rc=$?
  if [ "$rc" -ne 0 ]; then
    printf '%s\n' "$result" | grep '^FINDING' >&2 || true
    fail "PR hygiene check failed (exit $rc)"
  fi
}

scan_commits() {
  local commit
  git rev-list "$@" > "$tmp/commits" || fail "cannot enumerate outgoing commits; fetch the remote before retrying"
  : > "$tmp/text"
  : > "$tmp/diff"
  while IFS= read -r commit; do
    check_commit "$commit"
    git show -s --format='%B' "$commit" >> "$tmp/text" || fail "cannot inspect commit message $commit"
    # diff-tree -m compares a merge against every parent; git log -p omits
    # merge resolutions by default and would miss newly introduced secrets.
    added_lines "$tmp/patch" >> "$tmp/diff"
  done < "$tmp/commits"
  check_hygiene
}

scan_changes() {
  local path rc
  git diff --cached --no-renames --name-only -z --diff-filter=ACMT > "$tmp/paths" || fail "cannot inspect staged paths"
  check_paths "$tmp/paths"
  git diff --cached --no-renames > "$tmp/patch" || fail "cannot inspect staged changes"
  check_content "$tmp/patch"
  if [ "${1:-}" != "--pre-commit" ]; then
    git ls-files -z > "$tmp/paths" || fail "cannot inspect tracked paths"
    check_paths "$tmp/paths"
    git diff --no-renames > "$tmp/unstaged" || fail "cannot inspect working changes"
    cat "$tmp/unstaged" >> "$tmp/patch"
    git ls-files --others --exclude-standard -z > "$tmp/paths" || fail "cannot inspect untracked paths"
    check_paths "$tmp/paths"
    while IFS= read -r -d '' path; do
      git diff --no-index -- /dev/null "$path" > "$tmp/untracked"
      rc=$?
      [ "$rc" -le 1 ] || fail "cannot inspect untracked file"
      cat "$tmp/untracked" >> "$tmp/patch"
    done < "$tmp/paths"
    check_content "$tmp/patch"
  fi
  : > "$tmp/text"
  added_lines "$tmp/patch" > "$tmp/diff"
  check_hygiene
}

scan_ref() {
  local commit base
  commit=$(git rev-parse --verify --end-of-options "$1^{commit}" 2>/dev/null) || fail "cannot resolve pushed source ref"
  check_tree "$commit"
  base=$(git merge-base "$commit" origin/main 2>/dev/null || true)
  if [ -n "$base" ]; then scan_commits "$base..$commit"; else scan_commits "$commit"; fi
}

if [ "${1:-}" = --scan-ref ]; then
  [ "$#" -eq 2 ] || fail "missing pushed source ref"
  scan_ref "$2"
  exit 0
fi

if [ "${1:-}" = "--pre-commit" ]; then
  scan_changes --pre-commit
  if git rev-parse --verify MERGE_HEAD >/dev/null 2>&1; then
    "$SCRIPT_DIR/pre-merge-review-gate.sh" --git-merge || exit 2
  fi
  exit 0
fi

input=""
if [ "${1:-}" != "--scan" ] && [ ! -t 0 ]; then
  input=$(cat) || fail "cannot read hook input"
fi

if [ -n "$input" ] && jq -e 'type == "object"' >/dev/null 2>&1 <<< "$input"; then
  if jq -e '.toolCall | type == "object"' >/dev/null 2>&1 <<< "$input"; then
    IS_TOOLCALL=1
    jq -e '(.toolCall.args // {}) | type == "object"' >/dev/null 2>&1 <<< "$input" || fail "malformed toolCall args"
  fi
  jq -e '(.tool_input // {}) | type == "object"' >/dev/null 2>&1 <<< "$input" || fail "malformed tool_input"
  jq -e '(.arguments // {}) | type == "object"' >/dev/null 2>&1 <<< "$input" || fail "malformed arguments"
  jq -e '(.Arguments // {}) | type == "object"' >/dev/null 2>&1 <<< "$input" || fail "malformed Arguments"
  cmd=$(jq -r '(.toolCall.args.CommandLine // .toolCall.args.command // .toolCall.args.cmd // .tool_input.command // .tool_input.CommandLine // .tool_input.cmd // .arguments.command // .arguments.CommandLine // .arguments.cmd // .Arguments.command // .Arguments.CommandLine // .Arguments.cmd // .command // .CommandLine // empty)' <<< "$input")
  # Both adapters must handle quoting and compound commands identically;
  # hook-command.sh tokenizes the input without evaluating any shell code.
  source "$SCRIPT_DIR/hook-command.sh"
  scan_push_command() {
    if hook_git_command "$@" && [ "$HOOK_SUBCOMMAND" = push ]; then
      local root token ref skip=0 destination=0 deleting=0 i refs=() list=""
      root=$(git "${HOOK_GIT_OPTIONS[@]}" rev-parse --show-toplevel 2>/dev/null) || fail "cannot resolve push repository"
      for ((i=0; i<${#HOOK_ARGS[@]}; i++)); do
        token="${HOOK_ARGS[i]}"
        if [ "$skip" -eq 1 ]; then skip=0; continue; fi
        case "$token" in
          -o|--push-option|--receive-pack|--exec) skip=1 ;;
          --repo) destination=1; skip=1 ;;
          --repo=*) destination=1 ;;
          --delete|-d) deleting=1 ;;
          --all|--branches) list=refs/heads ;;
          --tags) list="${list:+$list }refs/tags" ;;
          --mirror) list=refs ;;
          -*) ;;
          *)
            if [ "$destination" -eq 0 ]; then destination=1; continue; fi
            ref="${token#+}"; ref="${ref%%:*}"
            [ -z "$ref" ] || refs+=("$ref") ;;
        esac
      done
      [ "$deleting" -eq 0 ] || return 0
      if [ -n "$list" ]; then
        git -C "$root" for-each-ref --format='%(refname)' $list > "$tmp/push-refs" || fail "cannot enumerate pushed refs"
        while IFS= read -r ref; do refs+=("$ref"); done < "$tmp/push-refs"
      fi
      if [ "${#refs[@]}" -eq 0 ]; then
        if ! (cd "$root" && "$SCRIPT_DIR/pre-push-secret-gate.sh" --scan) >/dev/null; then
          fail "outgoing changes failed secret/hygiene scan"
        fi
      else
        for ref in "${refs[@]}"; do
          if ! (cd "$root" && "$SCRIPT_DIR/pre-push-secret-gate.sh" --scan-ref "$ref") >/dev/null; then
            fail "outgoing ref $ref failed secret/hygiene scan"
          fi
        done
      fi
    fi
  }
  hook_each_command "$cmd" scan_push_command || fail "cannot parse shell hook command"
  if [ "$IS_TOOLCALL" -eq 1 ]; then
    printf '%s\n' '{"decision":"allow"}'
  fi
  exit 0
fi

if [ -n "$input" ] || [ "$#" -ge 2 ]; then
  while read -r local_ref local_sha remote_ref remote_sha extra; do
    [ -n "$local_ref" ] || continue
    [[ "$local_sha" =~ ^[0-9a-f]{40}$ && "$remote_sha" =~ ^[0-9a-f]{40}$ ]] && [ -n "$remote_ref" ] && [ -z "$extra" ] || fail "malformed pre-push input"
    [ "$local_sha" != 0000000000000000000000000000000000000000 ] || continue
    local_commit=$(git rev-parse --verify "$local_sha^{commit}" 2>/dev/null) || fail "pushed ref is not an available commit: $local_ref"
    check_tree "$local_commit"
    if [ "$remote_sha" = 0000000000000000000000000000000000000000 ]; then
      if [ "$#" -ge 2 ] && [[ "$1" =~ ^[A-Za-z0-9._-]+$ ]]; then
        scan_commits "$local_commit" --not "--remotes=$1"
      else
        scan_commits "$local_commit"
      fi
    else
      remote_commit=$(git rev-parse --verify "$remote_sha^{commit}" 2>/dev/null) || fail "remote commit is unavailable; fetch the remote before retrying"
      scan_commits "$remote_commit..$local_commit"
    fi
  done <<< "$input"
  exit 0
fi

scan_changes
scan_ref HEAD
echo "pre-push-secret-gate: scan clean."
