# tibber-pulse-bot

Lightweight Go service (`github.com/0Bu/tibber-pulse-bot`) that reads binary SML 1.04 meter frames from a local Tibber Pulse Bridge (WebSocket push or HTTP poll) and publishes JSON readings, bridge diagnostics, and Home Assistant MQTT Discovery to MQTT (or stdout). See [`docs/REFERENCE.md`](docs/REFERENCE.md) for CLI flags, payloads, and HA discovery details, and [`docs/BRIDGE.md`](docs/BRIDGE.md) for bridge setup (`param 39`).

- **Packages:** `cmd/tibber-pulse-bot/` (CLI/lifecycle), `cmd/sml-inspect/` (SML CLI), `internal/pulse/` (HTTP/WS bridge client), `internal/sml/` (SML 1.04 / OBIS / FNN parser), `internal/output/` (stdout/MQTT/Tee sinks), `internal/discovery/` (HA MQTT discovery), `chart/` (self-contained Helm chart), `scripts/` (verification & policy gates).
- **Non-goals:** HACS custom component, Tibber cloud GraphQL API, persistence/dashboards, HAN/SMGW (CMS-encrypted, different hardware/protocol).

## Protocol, MQTT & Code Invariants

- **Bridge quirks:** HTTP Basic Auth `admin:<9-char-password>` (`$TIBBER_PULSE_PASSWORD`). WS (`ws://<bridge>/ws`) frames `<header>BODY` and routinely drops every 30–60 s with EOF (`pulse.ErrPeerClosed` — reconnect silently, default `100ms`, fall back to HTTP poll on HTTP 404 or missing usable telegrams; stop on 401/403). Poll (`/node_data.json` or legacy `/data.json`) returns binary SML despite `.json`. `/nodes/1/data` is the SPA HTML route — never poll it. `status.json` `up_time` is in 10 ms FreeRTOS ticks (`/100` for seconds), whereas `metrics.json`/`nodes.json` timestamps are ms.
- **SML & identity:** Pure Go via `github.com/andig/gosml` (CRC-checked, wire-width decoding). DIN 43863-5 FNN Server-ID (`0x0A 0x01` + 3 ASCII mfg chars + gen + 4-byte BE serial) decodes to `manufacturer` + `meter_serial`. Never overwrite an ASCII manufacturer name (`LGZ`) with raw hex (`4c475a`).
- **MQTT & HA Discovery:** Live state publishes one JSON doc per telegram to `<prefix>/readings` and health to `<prefix>/diagnostics` (both non-retained; never reintroduce per-value state topics). Only `<prefix>/status` (`online`/`offline` LWT) and HA discovery configs are retained. Every numeric OBIS key in `internal/sml/parse.go` (`obisNames`) MUST have a matching entry in `internal/discovery/discovery.go` (`discovery.Sensors`); string metadata (`server_id`, `device_id`, `manufacturer`, `meter_serial`) is excluded (`TestObisNamesHaveDiscoverySpecs`, `TestCalculateExpiration`). Serialize meter transitions and discovery publications; record or retire configs only after broker acknowledgement.
- **Logging & style:** With `--mqtt-host`, emit one plain-text line per telegram (no ANSI escapes or `\r` overwrites); `--quiet` suppresses per-update lines. Add code to existing packages without premature abstractions; comments explain non-obvious *why* only; join background goroutines with `sync.WaitGroup` before closing sinks.
- **Versioning & Container:** Inject `main.version`/`main.commit` via `-ldflags`. GHCR tags publish only `:X.Y.Z` (no `:latest`); always pin immutable digests (`ghcr.io/0bu/tibber-pulse-bot:1.0.63@sha256:6f94e3984ba715465b7db246e748692997b48570bf0c8e8757482bbc3febc9ea`, updated by Renovate). Runtime is distroless non-root (`UID/GID 65532`, `readOnlyRootFilesystem: true`, `drop: [ALL]`).

## Security & Helm Guardrails

- Never commit `.env`/`.env.*` (only `.env.example` is tracked), keys, passwords, or private tokens; read credentials from env vars. Run `scripts/pre-push-secret-gate.sh --scan` before pushing.
- `chart/` fails closed unless **exactly one** of `pulse.password`, `pulse.sealedSecret.encryptedPassword`, or `pulse.existingSecret` is set, and guards required `pulse.host`/`mqtt.host`. Chart Secrets use `stringData`.

## Verification & Merge Gates

Run before committing or pushing:

```bash
test -z "$(gofmt -l .)" && go vet ./... && go test -cover ./...
scripts/check-drift.sh && scripts/selftest-policy.sh
helm lint chart
```

Hardware/transport changes also require stdout, MQTT, and Helm password-mode verification (see `$live-test` and `$chart-lint`).

- **Hooks & gates:** Run `scripts/install-hooks.sh` once per clone for Git hooks (`pre-commit`, `pre-push`, `pre-merge-commit`). `.agents/hooks.json` wires `scripts/pre-push-secret-gate.sh` and `scripts/pre-merge-review-gate.sh` fail-closed on `PreToolUse` (supporting both Antigravity `toolCall` and legacy tool payloads); `scripts/stop-verify.sh` checks Go/drift/policy before turn end.
- **PR Merge Gates ([`.github/pull_request_template.md`](.github/pull_request_template.md)):** `scripts/check-pr-gates.sh` (enforced in CI `pr-policy.yml` and pre-merge hook) requires bare head-SHA stamps (`- [x] \`$code-review\` clean — merge gate @ <12-char-sha>`) for: always `$code-review`, `$project-audit`, `$pr-hygiene-review`; plus `$ha-discovery-validate` (`internal/discovery|output|sml/` or `cmd/tibber-pulse-bot/`), `$chart-lint` (`chart/`), and `$live-test` (`internal/pulse|sml/`). Any push stales all stamps. Same-repo `renovate/*` PRs authored and committed exclusively by `bot@renovateapp.com` touching only Renovate-managed files are exempt via `check-pr-gates.sh --renovate-only`. Never weaken a gate, regex, or allowlist to pass CI.

## Agent Skills & Reviewers (`.agents/`)

Read-only reviewers in `.agents/agents/`: `go-reviewer` (`.agents/agents/go-reviewer.md`) and `secret-scanner` (`.agents/agents/secret-scanner.md`).

| Skill | Purpose |
|---|---|
| `code-review` | Convention, parity, and invariant review via `go-reviewer` (required merge gate) |
| `verify` | Full static verification (`gofmt`, `go vet`, `go test`, drift, policy, Helm) |
| `project-audit` | Doc drift, CLI flag parity, image pin, and path audit (`scripts/check-drift.sh`) |
| `pr-hygiene-review` | Privacy, secret, and English-prose review (`scripts/check-pr-hygiene.sh`) |
| `security-scan` | Vulnerability (`govulncheck`), credential, and `.gitignore` audit |
| `ha-discovery-validate` | HA MQTT Discovery parity, availability, and `expire_after` contract check |
| `chart-lint` | Helm chart validation across all three password modes and failure guards |
| `sml-inspect` | Decode SML 1.04 telegrams and verify OBIS / FNN server-ID mappings |
| `bridge-diag` | Safe diagnostics against Tibber Pulse Bridge endpoints |
| `live-test` | End-to-end verification against live bridge hardware (`scripts/test-live-transport.sh`) |
| `release` | Patch release verification and manual minor/major tagging (`scripts/release-tag.sh`) |
