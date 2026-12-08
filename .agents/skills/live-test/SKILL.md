---
name: live-test
description: Run automated live tests against the local Tibber Pulse Bridge at 192.168.107.118 (or custom IP). Tests HTTP endpoints, verifies SML decoding via sml-inspect, and checks live WebSocket push stream.
---

# Live Test Skill (`live-test`)

This skill runs automated live verification tests against a physical **Tibber Pulse Bridge** (default target: `192.168.107.118`).

## Prerequisites

- Go, curl, jq, Python 3 and GNU timeout.
- Local network reachability to `192.168.107.118`.
- `mosquitto_pub` / `mosquitto_sub` and a reachable MQTT broker (`$MQTT_HOST`, default `192.168.1.27`), or `LIVE_TEST_SKIP_MQTT=1` to skip that step explicitly.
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
   - Fetches WiFi RSSI, bridge battery voltage, bridge temperature, and link RSSI from `/nodes.json` and `/node_metrics.json` (legacy fallback `/metrics.json`).
3. **SML Binary Parsing**:
   - Fetches binary SML telegram from `/node_data.json?node_id=1` (legacy fallback `/data.json`).
   - Pipes into `cmd/sml-inspect` and requires a decoded meter serial, server ID or device ID.
4. **WebSocket Push Mode (`/ws`)**:
   - Runs `tibber-pulse-bot` live in push mode with `--reconnect-delay=100ms`.
   - Checks for actual decoded telegrams during the push observation window.
   - A polling fallback leaves the push check unverified.
5. **Live MQTT round-trip** (required; `LIVE_TEST_SKIP_MQTT=1` skips explicitly):
   - Needs `mosquitto_pub`/`mosquitto_sub` and a broker (`$MQTT_HOST`, arg 4) that accepts connections; otherwise the run **fails**. `LIVE_TEST_SKIP_MQTT=1` skips it explicitly, and the summary then says so — such a run does not satisfy the `$live-test` merge gate.
   - Runs the bot with `--mqtt-host --ha-discovery` and checks `tibber/pulse/readings` receives data, `tibber/pulse/status` turns `online`, diagnostics arrive with usable fields, and discovery configs carry `availability_topic`.
