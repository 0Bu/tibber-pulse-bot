---
name: code-review
description: >-
  Review pending tibber-pulse-bot diffs against project invariants (comment policy,
  no premature abstractions, OBIS-to-discovery parity, MQTT topic contracts, Helm
  guardrails, and version-injection wiring). Required merge gate before merging PRs.
---

# Code Review

Read-only review of the current branch diff (`git diff origin/main...HEAD`) before opening or merging a PR.

## Checklist

1. Run static checks first (`gofmt -l .`, `go vet ./...`, `go test ./...`, `scripts/check-drift.sh`, `scripts/selftest-policy.sh`).
2. Review the diff using `.agents/agents/go-reviewer.md`:
   - **Comment policy:** Comments explain non-obvious *why* only; flag comments restating code.
   - **Scope & simplicity:** No premature abstractions or unnecessary files; extend existing packages (`cmd/`, `internal/pulse|sml|output|discovery`).
   - **OBIS ↔ Discovery parity:** Numeric entries in `internal/sml/parse.go` (`obisNames`) match `internal/discovery/discovery.go` (`discovery.Sensors`); string metadata fields (`server_id`, `device_id`, `manufacturer`, `meter_serial`) remain excluded (`TestObisNamesHaveDiscoverySpecs`).
   - **MQTT & HA contracts:** Single JSON `<prefix>/readings` and `<prefix>/diagnostics` (non-retained), `<prefix>/status` (retained LWT), retained HA discovery configs.
   - **Concurrency & lifecycle:** Background goroutines shut down cleanly via `sync.WaitGroup` before closing sinks.
   - **Security & Helm:** No leaked credentials/env files; Helm password modes stay mutually exclusive and fail-closed.
3. Report findings grouped by `must-fix` and `consider` with `file:line`. Record `- [x] \`$code-review\` clean — merge gate @ <short-sha>` in the PR body only after zero `must-fix` findings remain on the current head.
