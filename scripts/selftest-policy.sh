#!/usr/bin/env bash
# Proves the policy scripts can still go RED. A gate that silently passes
# everything (e.g. a regex typo that makes grep error out and skip a gate)
# looks exactly like a clean PR, so CI runs this alongside the gates.
set -uo pipefail
cd "$(dirname "$0")/.."
REPO_ROOT="$(pwd)"
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
pass=0 failn=0
expect() {  # expected-rc, description, command...
  local want=$1 what=$2; shift 2
  "$@" >"$t/out" 2>&1; local rc=$?
  if [ "$rc" -eq "$want" ]; then pass=$((pass + 1)); else failn=$((failn + 1)); echo "FAIL: $what (rc=$rc, want $want)"; sed 's/^/  | /' "$t/out"; fi
}

H=1111111111111111111111111111111111111111
gate() { scripts/check-pr-gates.sh --body-file "$t/body" --head-sha "$H" --files-file "$t/files" "$@"; }
all_gates() {
  for g in code-review project-audit pr-hygiene-review ha-discovery-validate chart-lint live-test; do
    printf -- '- [x] `$%s` clean — merge gate @ %s\n' "$g" "${1:-111111111111}"
  done
}

# --- check-pr-gates.sh -------------------------------------------------------
printf 'README.md\n' > "$t/files"
all_gates > "$t/body";                                   expect 0 "all gates stamped at head" gate
all_gates 2222222 > "$t/body";                           expect 1 "stale stamp" gate
all_gates | sed 's/ @ .*//' > "$t/body";                 expect 1 "ticked without stamp" gate
all_gates | sed 's/\[x\]/[ ]/' > "$t/body";              expect 1 "unticked" gate
all_gates | sed 's/@ 111111111111/@ `111111111111`/' > "$t/body"; expect 1 "backticked stamp is no stamp" gate
{ echo '<!--'; all_gates; echo '-->'; } > "$t/body";     expect 1 "task lines inside an HTML comment do not count" gate
{ echo '```'; all_gates; echo '```'; } > "$t/body";      expect 1 "task lines inside a code fence do not count" gate
all_gates | grep -v chart-lint > "$t/body"
printf 'README.md\n' > "$t/files";                       expect 0 "chart-lint not required for docs-only" gate
printf 'chart/values.yaml\n' > "$t/files";               expect 1 "chart-lint required for chart/" gate
all_gates | grep -v live-test > "$t/body"
printf 'internal/pulse/ws.go\n' > "$t/files";            expect 1 "live-test required for internal/pulse" gate
all_gates | grep -v ha-discovery-validate > "$t/body"
printf 'internal/output/output.go\n' > "$t/files";       expect 1 "ha-discovery-validate required for internal/output" gate
: > "$t/files";                                          expect 2 "empty file list is an input error" gate
expect 2 "short head sha rejected" scripts/check-pr-gates.sh --body-file "$t/body" --head-sha 1111111 --files-file "$t/files"

# Renovate exemption: same repo + renovate/* + Renovate author + managed files only.
: > "$t/body"
printf 'chart/values.yaml\ndocker-compose.yml\n' > "$t/files"
meta() { printf '{"head":{"ref":"%s","repo":{"full_name":"%s"}},"base":{"repo":{"full_name":"0Bu/tibber-pulse-bot"}}}' "$1" "$2" > "$t/meta"; }
commits() { printf '[{"commit":{"author":{"email":"%s"},"committer":{"email":"%s"}}}]' "$1" "${2:-$1}" > "$t/commits"; }
rgate() { gate --meta-file "$t/meta" --commits-file "$t/commits"; }
meta renovate/x 0Bu/tibber-pulse-bot; commits bot@renovateapp.com; expect 0 "Renovate PR exempt" rgate
commits someone@users.noreply.github.com;                   expect 1 "hand-pushed commit on renovate/* not exempt" rgate
commits bot@renovateapp.com someone@users.noreply.github.com; expect 1 "Renovate commit amended by a person not exempt" rgate
commits bot@renovateapp.com; meta feature/x 0Bu/tibber-pulse-bot; expect 1 "non-renovate branch not exempt" rgate
meta renovate/x fork/tibber-pulse-bot;                       expect 1 "fork not exempt" rgate
meta renovate/x 0Bu/tibber-pulse-bot; printf 'internal/sml/parse.go\n' >> "$t/files"; expect 1 "Renovate PR touching code not exempt" rgate

# --renovate-only drives pr-policy.yml: 0 skips the review-record step and the
# PR-text part of hygiene inside the gates job, which still reports success.
ronly() { scripts/check-pr-gates.sh --renovate-only --files-file "$t/files" --meta-file "$t/meta" --commits-file "$t/commits"; }
printf 'Dockerfile\ngo.mod\ngo.sum\n.github/workflows/docker.yml\n' > "$t/files"
meta renovate/x 0Bu/tibber-pulse-bot; commits bot@renovateapp.com; expect 0 "renovate-only: verified Renovate update" ronly
commits bot@renovateapp.com someone@users.noreply.github.com;      expect 1 "renovate-only: amended commit is not Renovate" ronly
commits bot@renovateapp.com; meta feature/x 0Bu/tibber-pulse-bot;  expect 1 "renovate-only: other branch is not Renovate" ronly
meta renovate/x fork/tibber-pulse-bot;                             expect 1 "renovate-only: fork is not Renovate" ronly
meta renovate/x 0Bu/tibber-pulse-bot; printf '.github/renovate.json\n' >> "$t/files"; expect 1 "renovate-only: unmanaged file is not Renovate" ronly
expect 2 "renovate-only: missing commits file is an input error" scripts/check-pr-gates.sh --renovate-only --files-file "$t/files" --meta-file "$t/meta"
printf '[]' > "$t/commits"; printf 'go.mod\n' > "$t/files";        expect 1 "renovate-only: no commits is not Renovate" ronly
commits bot@renovateapp.com; sed -i.bak 's/]$/, 5]/' "$t/commits"; expect 1 "renovate-only: malformed commit after a Renovate one is not Renovate" ronly
commits bot@renovateapp.com; mkdir -p "$t/files.d"
expect 1 "renovate-only: unreadable file list is not Renovate" scripts/check-pr-gates.sh --renovate-only --files-file "$t/files.d" --meta-file "$t/meta" --commits-file "$t/commits"
expect 2 "renovate-only: option without a value is an input error" scripts/check-pr-gates.sh --renovate-only --files-file

# --- check-pr-hygiene.sh -----------------------------------------------------
# Fixtures are assembled at runtime so this file's own diff stays clean under
# the very check it tests.
at=@ dash=- key="PRIVATE KEY"
pw="A1B2${dash}C3D4"
hyg() { printf '%s\n' "$1" > "$t/text"; scripts/check-pr-hygiene.sh --text "$t/text" --diff /dev/null; }
expect 0 "clean English text"               hyg "fix: handle /ws 404 by falling back to poll (LGZ-81199038, v1.0.40)"
expect 0 "noreply trailer ignored"          hyg "Co-Authored-By: Someone <someone@example.com>"
expect 0 "password placeholder allowed"     hyg "TIBBER_PULSE_PASSWORD=XXXX-XXXX"
expect 1 "personal email"                   hyg "ping me at jane.doe${at}gmail.com"
expect 1 "phone number"                     hyg "call +49 170 12${dash}34567"
expect 1 "bridge-password-shaped token"     hyg "sticker says $pw"
expect 1 "private key"                      hyg "-----BEGIN OPENSSH $key-----"
expect 1 "German prose"                     hyg "Das ist nicht gut und wird entfernt"
printf '%s\n' "$pw" > "$t/diff"
expect 1 "password shape in diff" scripts/check-pr-hygiene.sh --text /dev/null --diff "$t/diff"
expect 0 "hygiene diagnostics redact detected values" bash -c '! grep -qF "$1" "$2"' _ "$pw" "$t/out"
expect 2 "hygiene rejects unreadable input" scripts/check-pr-hygiene.sh --text "$t/missing" --diff /dev/null
expect 2 "hygiene rejects a missing option value" scripts/check-pr-hygiene.sh --text

# --- install-hooks.sh --------------------------------------------------------
repo_t="$t/hook_repo"
mkdir -p "$repo_t"
(
  cd "$repo_t"
  git init -q
  git config core.hooksPath .custom-hooks
  "$REPO_ROOT/scripts/install-hooks.sh" >/dev/null 2>&1
)
expect 0 "install-hooks respects core.hooksPath" test -x "$repo_t/.custom-hooks/pre-push"
expect 0 "install-hooks installs pre-commit" test -x "$repo_t/.custom-hooks/pre-commit"
expect 0 "install-hooks installs pre-merge-commit" test -x "$repo_t/.custom-hooks/pre-merge-commit"
test_global_hooks_path() {
  local repo="$t/global_hooks_repo"
  mkdir -p "$repo"
  printf '[core]\n\thooksPath = %s\n' "$t/shared-hooks" > "$t/global_gitconfig"
  (
    cd "$repo"
    git init -q
    GIT_CONFIG_GLOBAL="$t/global_gitconfig" "$REPO_ROOT/scripts/install-hooks.sh" >/dev/null 2>&1
  )
}
expect 2 "install-hooks refuses a global core.hooksPath" test_global_hooks_path
expect 1 "install-hooks wrote nothing into the shared hooks dir" test -e "$t/shared-hooks/pre-push"

# --- pre-push-secret-gate.sh -------------------------------------------------
echo '{"name": "run_command", "arguments": {"CommandLine": "echo hello"}}' > "$t/tool_non_push"
expect 0 "non-push tool call passes through" scripts/pre-push-secret-gate.sh < "$t/tool_non_push"

(
  cd "$repo_t"
  touch .env.production
  git add -f .env.production 2>/dev/null
)
test_pre_commit_env() {
  (
    cd "$repo_t"
    "$REPO_ROOT/scripts/pre-push-secret-gate.sh" --pre-commit
  )
}
expect 2 "pre-commit blocks staged .env" test_pre_commit_env
(
  cd "$repo_t"
  git rm -f --cached .env.production >/dev/null 2>&1
  rm -f .env.production
)

sec_repo="$t/sec_repo"
mkdir -p "$sec_repo"
(
  cd "$sec_repo"
  git init -q
  git config user.email "test@example.com"
  git config user.name "Test"
  git config commit.gpgsign false
  git commit -q --allow-empty -m "initial"
  git branch -M main
  git checkout -q -b feat
  k="TIBBER"
  p="PASSWORD"
  v="secret1234"
  printf '%s_PULSE_%s=%s\n' "$k" "$p" "$v" > config.txt
  git add config.txt
  git commit -q -m "add secret"
  printf '%s_PULSE_%s=\n' "$k" "$p" > config.txt
  git add config.txt
  git commit -q -m "delete secret"
  git checkout -q main
)
feat_sha=$(git -C "$sec_repo" rev-parse feat)
printf 'refs/heads/feat %s refs/heads/feat 0000000000000000000000000000000000000000\n' "$feat_sha" > "$t/push_input"
test_pre_push_leak() {
  (
    cd "$sec_repo"
    "$REPO_ROOT/scripts/pre-push-secret-gate.sh" < "$t/push_input"
  )
}
expect 2 "pre-push catches secret deleted in later commit" test_pre_push_leak

# An added line that itself starts with "+", and a patch GNU grep would call
# binary (NUL past git's 8000-byte text probe), must still be scanned.
(
  cd "$sec_repo"
  git checkout -q -b plus main
  printf '+%s\n' "$pw" > plus.txt
  git add plus.txt
  git commit -q -m "plus-prefixed line"
  git checkout -q -b pluscred main
  printf '+%s_PULSE_%s=%s\n' TIBBER PASSWORD secret1234 > plus.patch
  git add plus.patch
  git commit -q -m "plus-prefixed credential"
  git checkout -q -b nul main
  { head -c 8200 /dev/zero | tr '\0' 'a'; printf '\n\0\n%s_PULSE_%s=%s\n' TIBBER PASSWORD secret1234; } > nul.txt
  git add nul.txt
  git commit -q -m "late NUL byte"
  git checkout -q main
)
test_pre_push_branch() {
  printf 'refs/heads/%s %s refs/heads/%s 0000000000000000000000000000000000000000\n' \
    "$1" "$(git -C "$sec_repo" rev-parse "$1")" "$1" > "$t/push_branch"
  (
    cd "$sec_repo"
    "$REPO_ROOT/scripts/pre-push-secret-gate.sh" < "$t/push_branch"
  )
}
expect 2 "pre-push scans added lines that start with +" test_pre_push_branch plus
expect 2 "pre-push catches a credential on a +-prefixed added line" test_pre_push_branch pluscred
expect 2 "pre-push scans patches grep would treat as binary" test_pre_push_branch nul

# --- pre-merge-review-gate.sh ------------------------------------------------
echo '{"tool_name": "bash", "tool_input": {"command": "git -C . merge feature"}}' > "$t/merge_unapproved"
expect 2 "blocks git merge without marker" scripts/pre-merge-review-gate.sh < "$t/merge_unapproved"

mkdir -p "$sec_repo/.agents"
printf '%s\n' "1111111111111111111111111111111111111111" > "$sec_repo/.agents/.review-marker"
printf '{"name": "run_command", "arguments": {"CommandLine": "git merge feat"}}\n' > "$t/merge_wrong_sha"
test_merge_wrong_sha() {
  (
    cd "$sec_repo"
    "$REPO_ROOT/scripts/pre-merge-review-gate.sh" < "$t/merge_wrong_sha"
  )
}
expect 2 "blocks git merge when marker SHA does not match" test_merge_wrong_sha

printf '%s\n' "$feat_sha" > "$sec_repo/.agents/.review-marker"
test_merge_matching_sha() {
  (
    cd "$sec_repo"
    "$REPO_ROOT/scripts/pre-merge-review-gate.sh" < "$t/merge_wrong_sha"
  )
}
expect 0 "allows git merge when marker SHA matches target" test_merge_matching_sha

# Regression fixtures use their own Git configuration and never install hooks
# in the user's checkout. Sensitive-looking strings are assembled at runtime.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
k=TIBBER p=PASSWORD v=syntheticsecret
fixture_init() {
  mkdir -p "$1"
  git -C "$1" init -q
  git -C "$1" config user.email fixture@example.com
  git -C "$1" config user.name Fixture
  git -C "$1" config commit.gpgsign false
  if [ "${2:-}" != root ]; then
    git -C "$1" commit -q --allow-empty -m baseline
    git -C "$1" branch -M main
    git -C "$1" update-ref refs/remotes/origin/main HEAD
  fi
}
fixture_commit() { git -C "$1" add -A && git -C "$1" commit -qm "$2"; }
secret_line() { printf '%s_PULSE_%s=%s\n' "$k" "$p" "$v"; }
scan_fixture() { (cd "$1" && "$REPO_ROOT/scripts/pre-push-secret-gate.sh" "${2:---scan}"); }
merge_command() {
  jq -n --arg cmd "$2" '{tool_name:"Bash",tool_input:{command:$cmd}}' > "$t/command"
  (cd "$1" && "$REPO_ROOT/scripts/pre-merge-review-gate.sh" < "$t/command")
}
push_fixture() {
  printf 'refs/heads/feat %s refs/heads/feat %s\n' "$2" "$3" > "$t/refs"
  (cd "$1" && "$REPO_ROOT/scripts/pre-push-secret-gate.sh" origin fixture < "$t/refs")
}
push_command() {
  jq -n --arg cmd "$2" '{tool_name:"Bash",tool_input:{command:$cmd}}' > "$t/command"
  (cd "$1" && "$REPO_ROOT/scripts/pre-push-secret-gate.sh" < "$t/command")
}
expect 2 "agent push inspects explicit source branch instead of checkout" push_command "$sec_repo" 'git push origin feat'
expect 2 "agent all-branches push inspects every branch" push_command "$sec_repo" 'git push --all origin'
expect 0 "explicit clean ref can be pushed from an unrelated checkout" push_command "$sec_repo" 'git push origin main:main'
push_toolcall() {
  jq -n --arg cmd "$2" '{toolCall:{name:"run_command",args:{CommandLine:$cmd}}}' > "$t/command"
  (cd "$1" && "$REPO_ROOT/scripts/pre-push-secret-gate.sh" < "$t/command" > "$t/toolcall-out")
}
merge_toolcall() {
  jq -n --arg cmd "$2" '{toolCall:{name:"run_command",args:{CommandLine:$cmd}}}' > "$t/command"
  (cd "$1" && "$REPO_ROOT/scripts/pre-merge-review-gate.sh" < "$t/command" > "$t/toolcall-out")
}
expect 2 "Antigravity toolCall push inspects explicit source branch" push_toolcall "$sec_repo" 'git push origin feat'
expect 0 "Antigravity toolCall blocked push emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny" and (.[0].reason | length > 0)' "$t/toolcall-out"
expect 0 "Antigravity toolCall clean push passes" push_toolcall "$sec_repo" 'git push origin main:main'
expect 0 "Antigravity toolCall clean push emits single allow JSON" jq -se 'length == 1 and .[0].decision == "allow"' "$t/toolcall-out"
expect 2 "Antigravity toolCall unapproved merge is blocked" merge_toolcall "$sec_repo" 'git merge origin/main'
expect 0 "Antigravity toolCall blocked merge emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny" and (.[0].reason | length > 0)' "$t/toolcall-out"
mcp_merge_toolcall() {
  jq -n --arg tool "$2" --argjson args "$3" '{toolCall:{name:"call_mcp_tool",args:{ServerName:"github",ToolName:$tool,Arguments:$args}}}' > "$t/command"
  (cd "$1" && "$REPO_ROOT/scripts/pre-merge-review-gate.sh" < "$t/command" > "$t/toolcall-out")
}
expect 2 "Antigravity call_mcp_tool merge_pull_request is blocked without valid approved PR" mcp_merge_toolcall "$sec_repo" 'merge_pull_request' '{"owner":"0Bu","repo":"tibber-pulse-bot","pullNumber":"invalid"}'
expect 0 "Antigravity call_mcp_tool blocked merge emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny" and (.[0].reason | length > 0)' "$t/toolcall-out"
expect 0 "Antigravity call_mcp_tool non-merge tool passes" mcp_merge_toolcall "$sec_repo" 'get_pull_request' '{"owner":"0Bu","repo":"tibber-pulse-bot","pullNumber":1}'
expect 0 "Antigravity call_mcp_tool non-merge emits single allow JSON" jq -se 'length == 1 and .[0].decision == "allow"' "$t/toolcall-out"
raw_hook_test() {
  local script="$1" payload="$2"
  printf '%s' "$payload" > "$t/command"
  (cd "$sec_repo" && "$REPO_ROOT/scripts/$script" < "$t/command" > "$t/toolcall-out")
}
expect 2 "Antigravity default_api:call_mcp_tool merge_pull_request is blocked" raw_hook_test pre-merge-review-gate.sh '{"toolCall":{"name":"default_api:call_mcp_tool","args":{"ServerName":"github","ToolName":"merge_pull_request","Arguments":{"owner":"0Bu","repo":"tibber-pulse-bot","pullNumber":"invalid"}}}}'
expect 0 "Antigravity default_api:call_mcp_tool blocked merge emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny"' "$t/toolcall-out"
expect 2 "Antigravity call_mcp_tool non-object JSON-string Arguments fails closed" raw_hook_test pre-merge-review-gate.sh '{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"github","ToolName":"merge_pull_request","Arguments":"[1,2,3]"}}}'
expect 0 "Antigravity call_mcp_tool non-object Arguments emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny"' "$t/toolcall-out"
expect 2 "Antigravity non-object toolCall.args fails closed in pre-merge-review-gate" raw_hook_test pre-merge-review-gate.sh '{"toolCall":{"name":"run_command","args":"gh pr merge 1"}}'
expect 0 "Antigravity non-object toolCall.args merge emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny"' "$t/toolcall-out"
expect 2 "Antigravity non-object toolCall.args fails closed in pre-push-secret-gate" raw_hook_test pre-push-secret-gate.sh '{"toolCall":{"name":"run_command","args":"git push origin main"}}'
expect 0 "Antigravity non-object toolCall.args push emits single deny JSON" jq -se 'length == 1 and .[0].decision == "deny"' "$t/toolcall-out"

root_repo="$t/root"
fixture_init "$root_repo" root
secret_line > "$root_repo/config.txt"
fixture_commit "$root_repo" root
expect 2 "root commit password is rejected" scan_fixture "$root_repo"

rename_repo="$t/renamed"
fixture_init "$rename_repo"
printf 'sample\n' > "$rename_repo/sample.txt"
fixture_commit "$rename_repo" "add sample"
git -C "$rename_repo" config diff.renames true
git -C "$rename_repo" mv sample.txt .env.production
expect 2 "pre-commit rejects forbidden destination of a rename" scan_fixture "$rename_repo" --pre-commit
git -C "$rename_repo" mv .env.production renamed.txt
expect 0 "pre-commit accepts allowed destination of a rename" scan_fixture "$rename_repo" --pre-commit

stage_repo="$t/staged"
fixture_init "$stage_repo"
secret_line > "$stage_repo/config.txt"
git -C "$stage_repo" add config.txt
expect 2 "manual scan includes staged credentials" scan_fixture "$stage_repo"
expect 2 "pre-commit rejects credential assignment" scan_fixture "$stage_repo" --pre-commit
git -C "$stage_repo" reset -q
expect 2 "manual scan includes working credentials" scan_fixture "$stage_repo"
printf '%s_PULSE_%s=\n' "$k" "$p" > "$stage_repo/config.txt"
expect 0 "empty credential assignment is allowed" scan_fixture "$stage_repo"
printf '%s_PULSE_%s=${CONFIGURED_PASSWORD}\n' "$k" "$p" > "$stage_repo/config.txt"
expect 0 "environment reference is allowed" scan_fixture "$stage_repo"
printf '%s_PULSE_%s=%s # example\n' "$k" "$p" "$v" > "$stage_repo/config.txt"
expect 2 "placeholder word in a comment cannot hide a credential" scan_fixture "$stage_repo"
printf '%s_PULSE_%s=%s # example=dummy\n' "$k" "$p" "$v" > "$stage_repo/config.txt"
expect 2 "placeholder assignment in a comment cannot hide a credential" scan_fixture "$stage_repo"
printf '%s_PULSE_%s=%s # example=${CONFIGURED_PASSWORD}\n' "$k" "$p" "$v" > "$stage_repo/config.txt"
expect 2 "environment reference in a comment cannot hide a credential" scan_fixture "$stage_repo"
rm "$stage_repo/config.txt"
mkdir -p "$stage_repo/nested directory"
touch "$stage_repo/nested directory/.env.sample"
git -C "$stage_repo" add -f 'nested directory/.env.sample'
expect 2 "only env.example is exempt" scan_fixture "$stage_repo" --pre-commit
git -C "$stage_repo" reset -q
rm "$stage_repo/nested directory/.env.sample"
touch "$stage_repo/.env.example"
git -C "$stage_repo" add -f .env.example
expect 0 "env.example remains allowed" scan_fixture "$stage_repo" --pre-commit
git -C "$stage_repo" reset -q
touch "$stage_repo/signing.key"
git -C "$stage_repo" add signing.key
expect 2 "pre-commit rejects a key file" scan_fixture "$stage_repo" --pre-commit
git -C "$stage_repo" reset -q
rm "$stage_repo/signing.key"

resolution_repo="$t/resolution"
fixture_init "$resolution_repo"
git -C "$resolution_repo" checkout -qb feat
echo safe > "$resolution_repo/feature.txt"
fixture_commit "$resolution_repo" feature
incoming=$(git -C "$resolution_repo" rev-parse HEAD)
git -C "$resolution_repo" checkout -q main
git -C "$resolution_repo" merge --no-commit --no-ff feat >/dev/null 2>&1
secret_line > "$resolution_repo/config.txt"
fixture_commit "$resolution_repo" resolution
expect 2 "merge resolution credential is rejected" scan_fixture "$resolution_repo"
expect 2 "unknown remote commit fails closed" push_fixture "$stage_repo" "$(git -C "$stage_repo" rev-parse HEAD)" "$H"
printf 'invalid ref input\n' > "$t/refs"
expect 2 "malformed native hook input fails closed" bash -c 'cd "$1"; "$2" origin fixture < "$3"' _ "$stage_repo" "$REPO_ROOT/scripts/pre-push-secret-gate.sh" "$t/refs"

env_repo="$t/env-history"
fixture_init "$env_repo"
mkdir -p "$env_repo/nested directory"
touch "$env_repo/nested directory/.env.production"
fixture_commit "$env_repo" environment
git -C "$env_repo" rm -q 'nested directory/.env.production'
fixture_commit "$env_repo" cleanup
env_sha=$(git -C "$env_repo" rev-parse HEAD)
expect 2 "deleted nested env is still blocked in history" push_fixture "$env_repo" "$env_sha" 0000000000000000000000000000000000000000
git -C "$env_repo" tag -a fixture -m fixture "$env_sha"
expect 2 "annotated tag is dereferenced and inspected" push_fixture "$env_repo" "$(git -C "$env_repo" rev-parse fixture)" 0000000000000000000000000000000000000000

expect 2 "abort does not exempt a later merge" merge_command "$sec_repo" 'git merge --abort && git merge main'
expect 2 "every merge in a compound command is reviewed" merge_command "$sec_repo" 'git merge feat && git merge main'
expect 0 "abort-only command is allowed" merge_command "$sec_repo" 'git merge --abort'
expect 0 "quoted merge target is resolved" merge_command "$sec_repo" 'git -C "." merge "feat"'
expect 0 "merge message is not a target" merge_command "$sec_repo" 'git merge -m "message with spaces" feat'
expect 0 "merge message file is not a target" merge_command "$sec_repo" 'git merge -F "message file" feat'
expect 0 "echoed merge text is not executed" merge_command "$sec_repo" 'echo "git merge main"'
git -C "$sec_repo" branch --set-upstream-to=feat main >/dev/null
expect 0 "implicit upstream merge checks incoming commit" merge_command "$sec_repo" 'git merge'
expect 2 "unapproved implicit upstream merge is rejected" merge_command "$sec_repo" 'git merge --no-ff main'
expect 2 "unresolved merge target fails closed" merge_command "$sec_repo" 'git merge unavailable'
expect 2 "approval cannot be recorded for an unknown object" bash -c 'cd "$1"; "$2" --approve-local unavailable' _ "$sec_repo" "$REPO_ROOT/scripts/pre-merge-review-gate.sh"
expect 0 "quoted repository path survives git options" merge_command "$stage_repo" "git -C \"$sec_repo\" -c merge.ff=false merge feat"
expect 2 "cd context applies to every chained merge" merge_command "$stage_repo" "cd \"$sec_repo\" && git merge main"

chain_repo="$t/hook chain"
fixture_init "$chain_repo"
cp -R "$REPO_ROOT/scripts" "$chain_repo/scripts"
printf '.agents/.review-marker\n' > "$chain_repo/.gitignore"
fixture_commit "$chain_repo" scripts
git -C "$chain_repo" update-ref refs/remotes/origin/main HEAD
mkdir -p "$chain_repo/.git/hooks"
printf '#!/usr/bin/env bash\ncat > legacy-input\nexit 1\n' > "$chain_repo/.git/hooks/pre-push"
chmod +x "$chain_repo/.git/hooks/pre-push"
(cd "$chain_repo" && scripts/install-hooks.sh >/dev/null)
(cd "$chain_repo" && scripts/install-hooks.sh >/dev/null)
expect 0 "reinstall preserves a single previous-hook backup" test "$(find "$chain_repo/.git/hooks" -name 'pre-push.backup.*' | wc -l | tr -d '[:space:]')" -eq 1
git init --bare -q "$t/remote.git"
git -C "$chain_repo" remote add fixture "$t/remote.git"
expect 1 "existing pre-push hook remains active" git -C "$chain_repo" push -q fixture main
expect 0 "existing hook receives complete pre-push ref input" grep -qE '^refs/heads/main [0-9a-f]{40} refs/heads/main 0{40}$' "$chain_repo/legacy-input"
git -C "$chain_repo" checkout -qb feature
echo safe > "$chain_repo/feature.txt"
fixture_commit "$chain_repo" feature
chain_incoming=$(git -C "$chain_repo" rev-parse HEAD)
git -C "$chain_repo" checkout -q main
expect 1 "native merge commit rejects an unapproved incoming commit" git -C "$chain_repo" merge --no-ff feature -m merge
expect 1 "later commit cannot bypass an unapproved no-commit merge" git -C "$chain_repo" commit -qm merge
expect 0 "explicit incoming commit can be approved" bash -c 'cd "$1"; scripts/pre-merge-review-gate.sh --approve-local "$2"' _ "$chain_repo" "$chain_incoming"
expect 0 "native merge commit accepts the approved incoming commit" git -C "$chain_repo" commit -qm merge
git -C "$chain_repo" checkout -qb feature-two
echo safe > "$chain_repo/feature-two.txt"
fixture_commit "$chain_repo" feature
chain_incoming=$(git -C "$chain_repo" rev-parse HEAD)
git -C "$chain_repo" checkout -q main
(cd "$chain_repo" && scripts/pre-merge-review-gate.sh --approve-local "$chain_incoming" >/dev/null)
expect 0 "native automatic merge accepts a pre-approved incoming commit" git -C "$chain_repo" merge --no-ff feature-two -m merge

api_dir="$t/api"
mkdir -p "$api_dir"
all_gates > "$t/api-body"
jq -n --rawfile body "$t/api-body" --arg head "$H" '{head:{sha:$head},body:$body,changed_files:1,commits:1}' > "$t/api-pr"
printf '[{"filename":"README.md"}]\n' > "$t/api-files"
printf '[{"commit":{"author":{"email":"fixture@example.com"},"committer":{"email":"fixture@example.com"}}}]\n' > "$t/api-commits"
cat > "$api_dir/curl" <<'EOF'
#!/usr/bin/env bash
url="${@: -1}"
printf '%s\n' "$url" >> "$POLICY_FIXTURE/api-urls"
case "$url" in
  */files\?*page=2) cat "$POLICY_FIXTURE/api-files-second" ;;
  */commits\?*page=2) cat "$POLICY_FIXTURE/api-commits-second" ;;
  */files\?*) cat "$POLICY_FIXTURE/api-files" ;;
  */commits\?*) cat "$POLICY_FIXTURE/api-commits" ;;
  *) cat "$POLICY_FIXTURE/api-pr" ;;
esac
EOF
chmod +x "$api_dir/curl"
api_merge() {
  POLICY_FIXTURE="$t" GH_TOKEN=fixture PATH="$api_dir:$PATH" scripts/pre-merge-review-gate.sh < "$t/api-input"
}
jq -n '{tool_name:"mcp__codex_apps__github_merge_pull_request",tool_input:{repository_full_name:"other/project",pr_number:42}}' > "$t/api-input"
expect 0 "current connector PR argument schema is supported" api_merge
expect 0 "connector repository is honored" grep -q '/repos/other/project/pulls/42$' "$t/api-urls"
jq -n '{tool_name:"mcp__codex_apps__github_enable_auto_merge",tool_input:{repository_full_name:"other/project",pr_number:42}}' > "$t/api-input"
expect 0 "current auto-merge tool schema is supported" api_merge
jq -n '{tool_name:"Bash",tool_input:{command:"gh -R other/project pr merge 42 --squash"}}' > "$t/api-input"
expect 0 "gh repository option before pr merge is honored" api_merge
jq -n '{tool_name:"Bash",tool_input:{command:"gh pr merge 42 --repo=other/project --match-head-commit=2222222222222222222222222222222222222222"}}' > "$t/api-input"
expect 2 "gh match-head-commit is checked against live head" api_merge
jq -n --arg sha 2222222222222222222222222222222222222222 '{tool_name:"mcp__codex_apps__github_merge_pull_request",tool_input:{repository_full_name:"other/project",pr_number:42,expected_head_sha:$sha}}' > "$t/api-input"
expect 2 "requested head cannot differ from fetched PR head" api_merge
all_gates 2222222 > "$t/api-body"
jq -n --rawfile body "$t/api-body" --arg head "$H" '{head:{sha:$head},body:$body,changed_files:1,commits:1}' > "$t/api-pr"
jq -n '{tool_name:"mcp__codex_apps__github_merge_pull_request",tool_input:{repository_full_name:"other/project",pr_number:42}}' > "$t/api-input"
expect 2 "live PR review stamps must match live head" api_merge
all_gates > "$t/api-body"
jq -n --rawfile body "$t/api-body" --arg head "$H" '{head:{sha:$head},body:$body,changed_files:1,commits:2}' > "$t/api-pr"
expect 2 "partial commit page cannot grant a merge" api_merge

jq '.changed_files = 101 | .commits = 101' "$t/api-pr" > "$t/api-large-pr"
mv "$t/api-large-pr" "$t/api-pr"
for endpoint in files commits; do
  cp "$t/api-$endpoint" "$t/api-$endpoint-second"
  jq '.[0] as $entry | [range(100) | $entry]' "$t/api-$endpoint-second" > "$t/api-$endpoint"
done
expect 0 "local merge checks all pages of files and commits" api_merge
expect 0 "second page of files was read" grep -q 'files?per_page=100&page=2$' "$t/api-urls"
expect 0 "second page of commits was read" grep -q 'commits?per_page=100&page=2$' "$t/api-urls"
printf '[]' > "$t/api-files-second"
expect 2 "missing second page of files blocks a merge" api_merge

# The image input comparison covers the full range from its specified baseline.
input_repo="$t/release-inputs"
fixture_init "$input_repo"
inputs_are() {
  local result
  result=$(cd "$input_repo" && "$REPO_ROOT/scripts/release-inputs-changed.sh" "$1" "$2") && [[ "$result" = "$3" ]]
}
mkdir -p "$input_repo"/{chart,cmd/sml-inspect,internal/sml,.github/workflows}
for file in README.md chart/values.yaml docker-compose.yml .github/workflows/test.yml cmd/sml-inspect/main.go internal/sml/parse_test.go; do
  echo fixture > "$input_repo/$file"
done
fixture_commit "$input_repo" "docs, pins, tests, and inspection CLI"
expect 0 "docs, pins, tests and inspection CLI do not release" inputs_are HEAD^ HEAD false
echo fixture > "$input_repo/internal/sml/parse.go"
fixture_commit "$input_repo" "image code"
echo more >> "$input_repo/README.md"
fixture_commit "$input_repo" "documentation"
expect 0 "multi-commit push ending with documentation still releases code" inputs_are HEAD~2 HEAD true
expect 0 "docs alone do not change the image" inputs_are HEAD^ HEAD false
expect 0 "new main branch checks its initial tree" inputs_are 0000000000000000000000000000000000000000 HEAD true
git -C "$input_repo" mv internal/sml/parse.go cmd/sml-inspect/parse.go
fixture_commit "$input_repo" "move code out of the image"
expect 0 "removing an image input triggers release" inputs_are HEAD^ HEAD true
for file in go.mod go.sum Dockerfile .dockerignore; do
  echo fixture > "$input_repo/$file"
  fixture_commit "$input_repo" "update build input"
  expect 0 "$file triggers a release" inputs_are HEAD^ HEAD true
done
expect 128 "unknown push base cannot authorize a tag" bash -c 'cd "$1" && "$2" "$3" HEAD' _ "$input_repo" "$REPO_ROOT/scripts/release-inputs-changed.sh" "$H"

# A retry can recover a tag whose dispatch failed, even after a later release.
# An older *untagged* commit must never receive the next version number.
release_repo="$t/release"
fixture_init "$release_repo"
git init -q --bare "$t/release-origin"
git -C "$release_repo" remote add origin "$t/release-origin"
release() { (cd "$release_repo" && "$REPO_ROOT/scripts/release-tag.sh" "$1"); }
release_is() {
  local result
  result=$(release "$1") && [[ "$result" = "$2" ]]
}
first=$(git -C "$release_repo" rev-parse HEAD)
expect 0 "no initial tag for an empty image tree" release_is "$first" ""
printf 'package meter\n\nconst reading = 1\n' > "$release_repo/meter.go"
cat > "$release_repo/meter_test.go" <<'EOF'
package meter

import "testing"

func TestReading(t *testing.T) {
	if reading != 1 {
		t.Fatal(reading)
	}
}
EOF
fixture_commit "$release_repo" "initial image"
first=$(git -C "$release_repo" rev-parse HEAD)
git -C "$release_repo" push -q origin main
expect 0 "initial release tag" release_is "$first" v0.1.0
replace_in_file() { sed -i.bak "$1" "$2" && rm -f "$2.bak"; }
replace_in_file 's/reading = 1/reading = 42/' "$release_repo/meter.go"
fixture_commit "$release_repo" "image change with failing checks"
older=$(git -C "$release_repo" rev-parse HEAD)
replace_in_file 's/reading != 1/reading != 42/' "$release_repo/meter_test.go"
fixture_commit "$release_repo" "fix only the test"
newer=$(git -C "$release_repo" rev-parse HEAD)
git -C "$release_repo" push -q origin main
expect 0 "green test-only fix releases the pending image change" release_is "$newer" v0.1.1
expect 0 "recovery tag points at the tested SHA" test "$(git --git-dir="$t/release-origin" rev-parse refs/tags/v0.1.1)" = "$newer"
expect 0 "retry missing dispatch for original tag" release_is "$first" v0.1.0
expect 0 "superseded untagged commit yields no dispatch" release_is "$older" ""
echo documentation > "$release_repo/README.md"
mkdir "$release_repo/chart"
echo 'tag: 0.1.1' > "$release_repo/chart/values.yaml"
fixture_commit "$release_repo" "update release pins and documentation"
expect 0 "pin and documentation push after release yields no dispatch" release_is HEAD ""
echo 'const temporary = 7' >> "$release_repo/meter.go"
fixture_commit "$release_repo" "unreleased change"
temporary=$(git -C "$release_repo" rev-parse HEAD)
git -C "$release_repo" checkout "$newer" -- meter.go
fixture_commit "$release_repo" "revert unreleased change"
git -C "$release_repo" push -q origin main
expect 0 "reverted image inputs yield no dispatch" release_is HEAD ""
expect 0 "late green run cannot publish a reverted change" release_is "$temporary" ""
echo 'package meter' > "$release_repo/bridge.go"
fixture_commit "$release_repo" "unrelated image change after complete revert"
candidate=$(git -C "$release_repo" rev-parse HEAD)
git -C "$release_repo" push -q origin main
expect 0 "an unrelated later change cannot revive the reverted release" release_is "$temporary" ""
expect 1 "superseded commit did not consume the next tag" git -C "$release_repo" show-ref --verify --quiet refs/tags/v0.1.2
echo more >> "$release_repo/README.md"
fixture_commit "$release_repo" "later documentation push"
git -C "$release_repo" push -q origin main
git --git-dir="$t/release-origin" update-ref refs/tags/v0.1.2 "$newer"
expect 1 "racing tag creation rejects conflicting revision" release "$candidate"
expect 0 "conflict preserves remote release tag" test "$(git --git-dir="$t/release-origin" rev-parse refs/tags/v0.1.2)" = "$newer"
expect 1 "rejected push leaves no local candidate tag" git -C "$release_repo" show-ref --verify --quiet refs/tags/v0.1.2
git --git-dir="$t/release-origin" update-ref -d refs/tags/v0.1.2 "$newer"
expect 0 "later docs allow release of the original checked image" release_is "$candidate" v0.1.2
expect 0 "the unrelated change receives its own tag after the revert" test "$(git --git-dir="$t/release-origin" rev-parse refs/tags/v0.1.2)" = "$candidate"
expect 0 "later docs do not release that image twice" release_is HEAD ""
replace_in_file 's/reading = 42/reading = 2/' "$release_repo/meter.go"
replace_in_file 's/reading != 42/reading != 2/' "$release_repo/meter_test.go"
fixture_commit "$release_repo" "tested image change"
green=$(git -C "$release_repo" rev-parse HEAD)
replace_in_file 's/reading = 2/reading = 3/' "$release_repo/meter.go"
fixture_commit "$release_repo" "later code breaks the test"
git -C "$release_repo" push -q origin main
expect 0 "a later failing push leaves the prior green code releasable" release_is "$green" v0.1.3
expect 0 "the new tag selects the green SHA" test "$(git --git-dir="$t/release-origin" rev-parse refs/tags/v0.1.3)" = "$green"
replace_in_file 's/reading != 2/reading != 3/' "$release_repo/meter_test.go"
fixture_commit "$release_repo" "fix the failing expectation"
tested=$(git -C "$release_repo" rev-parse HEAD)
git -C "$release_repo" checkout -qb topic
git -C "$release_repo" checkout "$green" -- meter.go
fixture_commit "$release_repo" "restore release inputs only on topic branch"
replace_in_file 's/reading = 2/reading = 4/' "$release_repo/meter.go"
fixture_commit "$release_repo" "change topic branch before merge"
git -C "$release_repo" checkout -q main
git -C "$release_repo" merge -q --no-ff -m "merge topic with different final inputs" topic
git -C "$release_repo" push -q origin main
expect 0 "a side branch revert never present on main leaves its green candidate eligible" release_is "$tested" v0.1.4
git -C "$release_repo" checkout -qb unmerged
echo 'const local = 8' >> "$release_repo/meter.go"
fixture_commit "$release_repo" "unmerged image change"
expect 1 "reject commit outside current main history" release HEAD
git -C "$release_repo" checkout -qb divergent "$first"
git -C "$release_repo" commit -q --allow-empty -m "diverged release history"
expect 1 "reject divergent commit history" release HEAD
git -C "$release_repo" checkout -q main
git -C "$release_repo" commit -q --allow-empty -m "manual minor release"
git -C "$release_repo" tag -a v0.2.0 -m "manual minor release"
git -C "$release_repo" push -q origin refs/tags/v0.2.0
expect 0 "reuse annotated remote tag after dispatch failure" release_is HEAD v0.2.0
git --git-dir="$t/release-origin" update-ref refs/tags/v0.2.0 "$first"
expect 1 "remote release tag revision must match expected commit" release HEAD

registry="$t/registry"
mkdir -p "$registry"
cat > "$registry/docker" <<'EOF'
#!/usr/bin/env bash
case "$REGISTRY_CASE" in
  found|wrong|missing-platform)
    jq -n --arg amd "$REVISION" --arg arm "$ARM_REVISION" '
      def config($sha): {config:{Labels:{"org.opencontainers.image.revision":$sha}}};
      {"linux/amd64": config($amd)} + (if $arm=="" then {} else {"linux/arm64":config($arm)} end)' ;;
  empty) exit 0 ;;
  missing) echo "ERROR: $4: not found" >&2; exit 1 ;;
  *) echo "registry unavailable" >&2; exit 1 ;;
esac
EOF
chmod +x "$registry/docker"
release_image() {
  local result
  result=$(PATH="$registry:$PATH" REGISTRY_CASE="$1" REVISION="$newer" ARM_REVISION="$2" \
    "$REPO_ROOT/scripts/release-image-exists.sh" example.org/bot:1.0.0 "$newer") || return 1
  [[ "$result" = "$3" ]]
}
expect 0 "unpublished release can be built" release_image missing "" false
expect 0 "retry keeps the published digest" release_image found "$newer" true
expect 1 "mismatched platform revision stops publication" release_image wrong "$first" true
expect 1 "missing platform stops publication" release_image missing-platform "" true
expect 1 "empty registry metadata stops publication" release_image empty "" true
expect 1 "registry outage stops publication" release_image unavailable "" false

# --- check-drift.sh ----------------------------------------------------------
expect 0 "repository tree has no drift" scripts/check-drift.sh

# A matching pin in the remaining files or a comment must not mask a changed image.
drift_repo="$t/drift"
mkdir -p "$drift_repo"
cp -R chart cmd docs internal scripts .agents .github AGENTS.md README.md docker-compose.yml .env.example "$drift_repo/"
expect 0 "pin fixture starts clean" "$drift_repo/scripts/check-drift.sh"
sed -i.bak 's/^  repository: .*/  repository: example.org\/different-image/' "$drift_repo/chart/values.yaml"
expect 1 "chart repository must match the pinned image" "$drift_repo/scripts/check-drift.sh"
mv "$drift_repo/chart/values.yaml.bak" "$drift_repo/chart/values.yaml"
sed -i.bak 's/^    image: \(.*\)$/    image: example.org\/different-image # \1/' "$drift_repo/docker-compose.yml"
expect 1 "a Compose comment cannot substitute for its image pin" "$drift_repo/scripts/check-drift.sh"
mv "$drift_repo/docker-compose.yml.bak" "$drift_repo/docker-compose.yml"
sed -i.bak 's/@sha256:/@missing-digest:/' "$drift_repo/README.md"
expect 1 "a missing README pin is detected" "$drift_repo/scripts/check-drift.sh"

echo "selftest-policy: $pass passed, $failn failed"
[ "$failn" -eq 0 ]
