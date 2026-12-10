#!/usr/bin/env bash
# Mechanical doc-drift gate: the subset of the project-audit skill that has a
# reliable shape, so CI (test.yml) and the Stop hook can enforce it instead of
# relying on someone remembering to run the audit. Judgement calls (is the
# README claim still *true*?) stay in the project-audit skill.
#
# Exit: 0 = clean, 1 = drift found.
set -uo pipefail
cd "$(dirname "$0")/.."

fail=0
drift() { echo "DRIFT: $*"; fail=1; }
ok() { echo "ok:    $*"; }

# 1. CLI flags <-> docs/REFERENCE.md flag table, both directions.
code_flags=$(grep -oE 'flag\.(String|Bool|Int|Duration)\("[a-z0-9-]+"' cmd/tibber-pulse-bot/main.go \
  | sed -E 's/.*\("//; s/"$//' | sort -u)
doc_flags=$(grep -oE '^\| `-{1,2}[a-z0-9-]+`' docs/REFERENCE.md | sed -E 's/^\| `-{1,2}//; s/`$//' | sort -u)
n=0
for f in $code_flags; do
  grep -qx -- "$f" <<<"$doc_flags" || { drift "flag --$f (cmd/tibber-pulse-bot/main.go) missing from docs/REFERENCE.md 'CLI Flags' table"; n=1; }
done
for f in $doc_flags; do
  grep -qx -- "$f" <<<"$code_flags" || { drift "docs/REFERENCE.md documents --$f, which cmd/tibber-pulse-bot/main.go no longer defines"; n=1; }
done
[ "$n" = 0 ] && ok "CLI flags match docs/REFERENCE.md ($(wc -w <<<"$code_flags") flags)"

# 2. Every .Values path a chart template reads is documented in chart/README.md.
n=0
for v in $(grep -rhoE '\.Values\.[A-Za-z0-9_.]+' chart/templates/ | sed 's/^\.Values\.//' | sort -u); do
  # A documented parent (e.g. `resources`) covers its children; documented
  # children cover a parent read as a whole (e.g. `pulse.sealedSecret`).
  covered=0 p="$v"
  grep -qF "| \`$v." chart/README.md && covered=1
  while [ -n "$p" ]; do
    grep -qF "| \`$p\`" chart/README.md && { covered=1; break; }
    [ "${p%.*}" = "$p" ] && break
    p="${p%.*}"
  done
  [ "$covered" = 1 ] || { drift "chart value '$v' is used in chart/templates but not in chart/README.md's values table"; n=1; }
done
[ "$n" = 0 ] && ok "chart template values documented in chart/README.md"

# 3. One pinned image version+digest everywhere; Chart.yaml appVersion agrees.
pin_pattern='[0-9]+\.[0-9]+\.[0-9]+@sha256:[a-f0-9]{64}'
image='ghcr\.io/0bu/tibber-pulse-bot'
repository=ghcr.io/0bu/tibber-pulse-bot
chart_image_value() {
  awk -v key="$1:" '/^[^[:space:]#]/ {image = ($1 == "image:")} image && $1 == key {print $2}' chart/values.yaml | tr -d "\"'"
}
pin=$(chart_image_value tag)
if [ "$(chart_image_value repository)" != "$repository" ]; then
  drift "chart/values.yaml must pin the $repository image"
fi
compose_image=$(awk '
  /^[^[:space:]#]/ {services = ($1 == "services:"); bot = 0}
  /^  [^[:space:]#]/ {bot = services && $1 == "tibber-pulse-bot:"}
  bot && /^    image:/ {print $2}' docker-compose.yml | tr -d "\"'")
if [ "$compose_image" != "$repository:$pin" ]; then
  drift "docker-compose.yml must pin the chart image repository, version and digest"
fi
app=$(sed -nE 's/^appVersion:[[:space:]]*"?([^"]+)"?[[:space:]]*$/\1/p' chart/Chart.yaml)
if ! [[ "$pin" =~ ^${pin_pattern}$ ]] || [ "${pin%%@*}" != "$app" ]; then
  drift "chart image tag must pin appVersion $app and a SHA-256 digest"
fi
for file in README.md AGENTS.md; do
  pins=$(grep -oE "$image:[A-Za-z0-9_@.:-]+" "$file" | sed 's/^[^:]*://' | sort -u)
  if [[ -z "$pins" || "$pins" != "$pin" ]]; then
    drift "$file must pin the chart image version and digest"
  fi
done
if [ "$fail" = 0 ]; then ok "image pin ${pin%%@*} consistent in chart, Compose and docs"; fi

# 4. Repo paths named in AGENTS.md exist (build outputs excluded).
n=0
for doc in AGENTS.md; do
  [ -f "$doc" ] || continue
  for p in $(grep -oE '(cmd|internal|chart|scripts|\.agents|\.github)/[A-Za-z0-9._/-]*[A-Za-z0-9_]' "$doc" | sort -u); do
    case "$p" in chart/charts*|dist*) continue ;; esac
    [ -e "$p" ] || { drift "$doc references missing path $p"; n=1; }
  done
done
[ "$n" = 0 ] && ok "paths referenced in AGENTS.md exist"

# 5. Skill registry: directory name == frontmatter name, and every skill is
#    listed in AGENTS.md "Agent Skills".
n=0
for d in .agents/skills/*/; do
  s=$(basename "$d")
  [ -f "$d/SKILL.md" ] || { drift "$d has no SKILL.md"; n=1; continue; }
  name=$(sed -nE '2,5s/^name:[[:space:]]*//p' "$d/SKILL.md" | head -1)
  [ "$name" = "$s" ] || { drift "$d/SKILL.md frontmatter name '$name' != directory '$s'"; n=1; }
  grep -qF "\`$s\`" AGENTS.md || { drift "skill '$s' not listed in AGENTS.md > Agent Skills"; n=1; }
done
[ "$n" = 0 ] && ok "skills registry consistent ($(ls -d .agents/skills/*/ | wc -l) skills)"

# 6. Go test names cited by skills / agents / docs still exist (prefix match,
#    as `go test -run` does).
tests=$(grep -rhoE '^func (Test[A-Za-z0-9_]+)' --include='*_test.go' . | sed 's/^func //' | sort -u)
n=0
for t in $(grep -rhoE '\bTest[A-Z][A-Za-z0-9_]*' .agents AGENTS.md | sort -u); do
  grep -q "^$t" <<<"$tests" || { drift "test '$t' cited in .agents/ or docs matches no Go test"; n=1; }
done
[ "$n" = 0 ] && ok "Go test names cited in skills/docs exist"

# 7. Every variable docker-compose.yml requires exists in .env.example.
n=0
for v in $(grep -oE '\$\{[A-Z0-9_]+:\?' docker-compose.yml | sed -E 's/^\$\{//; s/:\?$//' | sort -u); do
  grep -qE "^$v=" .env.example || { drift "docker-compose.yml requires \$$v but .env.example lacks it"; n=1; }
done
[ "$n" = 0 ] && ok "docker-compose required vars present in .env.example"

if [ "$fail" -ne 0 ]; then
  echo "check-drift: FAILED — fix the docs (or code) above; see the project-audit skill for context." >&2
  exit 1
fi
echo "check-drift: clean"
