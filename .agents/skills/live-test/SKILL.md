---
name: live-test
description: Run automated live tests against the local Tibber Pulse Bridge at 192.168.107.118 (or custom IP). Tests HTTP endpoints, verifies SML decoding via sml-inspect, and checks live WebSocket push stream.
---

# Live Test Skill (`live-test`)

This skill runs automated live verification tests against a physical **Tibber Pulse Bridge** (default target: `192.168.107.118`).

## Prerequisites

- Go, curl, jq, Python 3, GNU timeout, and a running Docker daemon (e.g., Colima or Docker Desktop).
- Local network reachability to `192.168.107.118`.
- `mosquitto_pub` and `mosquitto_sub` must be run via Docker using the `eclipse-mosquitto:2` container image (override with `$LIVE_TEST_MOSQUITTO_IMAGE`), so no local Mosquitto client installation is required, alongside a reachable MQTT broker (`$MQTT_HOST`, default `192.168.1.27`), or `LIVE_TEST_SKIP_MQTT=1` to skip that step explicitly.
- Bridge password configured via `$TIBBER_PULSE_PASSWORD` or in `.env` (9-char sticker password, format `XXXX-XXXX`). Never paste the real value into this file.

## Quick Start

Run the automated live verification script:

```bash
bash .agents/skills/live-test/scripts/run_live_test.sh [BRIDGE_IP] [PASSWORD] [NODE_ID] [MQTT_HOST]
```

Or simply (inheriting defaults `192.168.107.118` and password from `.env`/env):

```bash
bash .agents/skills/live-test/scripts/run_live_test.sh
```

## What This Skill Tests

1. **HTTP Reachability & Basic Auth**:
   - Queries `http://<bridge-ip>/status.json?timeout=0` with `admin:<password>`.
   - Confirms HTTP 200 and validates credentials.
2. **Bridge Diagnostics & Nodes**:
   - Requires WiFi RSSI from `/status.json`, boolean availability for the selected node from `/nodes.json`, and at least one numeric meter diagnostic from `/node_metrics.json` (legacy fallback `/metrics.json`). Supported diagnostics are battery voltage, temperature, link RSSI and the cumulative corrupt-reading count. A valid alias or measurement remains usable when another optional field is malformed. An explicitly returned node ID must match the requested node.
3. **SML Binary Parsing**:
   - Captures binary SML for the selected node through the bot's HTTP poll client. It starts with `/node_data.json` and tries `/data.json` after a 404 or an unusable HTTP 200 body. A 401 or 403 stops the test. Transient failures are retried up to five times in total.
   - Runs `cmd/sml-inspect` on the exact bytes accepted by the poll client and requires a decoded meter serial, server ID or device ID.
4. **WebSocket Push Mode (`/ws`)**:
   - Runs `tibber-pulse-bot` live in push mode (`--ws-idle-timeout 5s --interval 3s --reconnect-delay 100ms`) for 12s.
   - Verifies decoded telegrams and reports whether the stdout process published via WebSocket or switched to polling. Set `LIVE_TEST_REQUIRE_PUSH=1` to require a confirmed WebSocket publication and reject a switch to polling in each bot process.
5. **Live MQTT round-trip** (required; `LIVE_TEST_SKIP_MQTT=1` skips explicitly):
   - Always runs `mosquitto_pub`/`mosquitto_sub` inside ephemeral `--rm` Docker containers from `eclipse-mosquitto:2` (or `$LIVE_TEST_MOSQUITTO_IMAGE`). Requires a running Docker daemon (e.g. Colima/Docker Desktop) and a broker (`$MQTT_HOST`, arg 4) that accepts connections; otherwise the run **fails**. `LIVE_TEST_SKIP_MQTT=1` skips it explicitly, and the summary then says so — such a run does not satisfy the `$live-test` merge gate.
   - Uses per-run state and discovery prefixes under `tibber-livetest/<run-id>/`. Checks meter readings, usable diagnostics, online and offline status, and the availability topic in the discovery configs.
   - Checks the independent MQTT process log for its own WebSocket publication or polling fallback. In strict mode both the stdout and MQTT processes must complete the sample window on WebSocket.
