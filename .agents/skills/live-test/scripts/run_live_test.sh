#!/usr/bin/env bash
# run_live_test.sh — Automated live verification against Tibber Pulse Bridge
set -euo pipefail

BRIDGE_IP="${1:-${TIBBER_PULSE_HOST:-192.168.107.118}}"
PASSWORD="${2:-${TIBBER_PULSE_PASSWORD:-}}"
NODE_ID="${3:-1}"
MQTT_HOST="${4:-${MQTT_HOST:-192.168.1.27}}"

# If password not provided in env/arg, try reading from .env
if [[ -z "$PASSWORD" && -f .env ]]; then
  PASSWORD=$(grep -E '^TIBBER_PULSE_PASSWORD=' .env | cut -d'=' -f2- | tr -d '"' | tr -d "'" || true)
fi

if [[ -z "$PASSWORD" ]]; then
  echo "Error: Bridge password not specified. Set \$TIBBER_PULSE_PASSWORD, add to .env, or pass as arg 2." >&2
  exit 1
fi

# Keep the password out of the process list: the bot reads it from the
# environment, curl from a config on stdin.
export TIBBER_PULSE_PASSWORD="$PASSWORD"
CURL_PW=${PASSWORD//\\/\\\\}
CURL_PW=${CURL_PW//\"/\\\"}
bridge_curl() { printf 'user = "admin:%s"\n' "$CURL_PW" | curl --max-time 10 -K - "$@"; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
[[ "$NODE_ID" =~ ^[1-9][0-9]*$ ]] || { echo "Invalid node ID" >&2; exit 1; }

echo "==================================================================="
echo "Tibber Pulse Bridge Live Test"
echo "Target Bridge: $BRIDGE_IP (Node: $NODE_ID)"
echo "MQTT Target:   $MQTT_HOST"
echo "Date:          $(date)"
echo "==================================================================="

# 1. HTTP Ping / Reachability
echo ""
echo "[1/5] Checking bridge HTTP reachability and credentials..."
HTTP_CODE=$(bridge_curl -s -o /dev/null -w "%{http_code}" "http://${BRIDGE_IP}/status.json?timeout=0" || true)
if [[ "$HTTP_CODE" == "200" ]]; then
  echo "  ✓ HTTP 200 OK — Bridge reachable & authenticated"
elif [[ "$HTTP_CODE" == "401" ]]; then
  echo "  ✗ HTTP 401 Unauthorized — Password incorrect!" >&2
  exit 1
else
  echo "  ✗ HTTP check failed with code: $HTTP_CODE (Bridge unreachable?)" >&2
  exit 1
fi

# 2. Query Diagnostics Endpoints
echo ""
echo "[2/5] Querying bridge status, nodes, and metrics..."
STATUS_JSON=$(bridge_curl -fsS "http://${BRIDGE_IP}/status.json?timeout=0")
WIFI_RSSI=$(jq -er '.wifi_status.rssi | numbers' <<< "$STATUS_JSON")
NODES_JSON=$(bridge_curl -fsS "http://${BRIDGE_IP}/nodes.json")
NODE=$(jq -ce --argjson id "$NODE_ID" '
  if type == "array" then first(.[] | select(.node_id == $id))
  else select(.node_id == null or .node_id == $id) end
  | select((.available | type) == "boolean")' <<< "$NODES_JSON")

[[ -n "$WIFI_RSSI" && -n "$NODE" ]] || { echo "Missing WiFi RSSI or node availability" >&2; exit 1; }

METRICS=""
for endpoint in node_metrics.json metrics.json; do
  if data=$(bridge_curl -fsS "http://${BRIDGE_IP}/${endpoint}?node_id=${NODE_ID}") &&
     METRICS=$(jq -ce --argjson id "$NODE_ID" '
       select(all(.node_id, .node.node_id, .node_status.node_id; . == null or . == $id))
       | . as $env | (.node // .node_status // .) |
       {battery_voltage: (.battery_voltage // .node_battery_voltage),
        temperature: (.temperature // .node_temperature),
        rssi: (.avg_rssi // .node_avg_rssi),
        corrupt_readings: ($env.ir.invalid_meter_readings_count //
          $env.hub.meter_corrupt_reading_count_recv //
          $env.hub_attachments.meter_corrupt_reading_count_recv // .meter_corrupt_reading_count_recv)}
       | with_entries(select(.value | type == "number")) | select(length > 0)' <<< "$data"); then
    break
  fi
done
[[ -n "$METRICS" ]] || { echo "No supported bridge metrics received" >&2; exit 1; }
echo "  ✓ Status:   WiFi RSSI=${WIFI_RSSI} dBm"
echo "  ✓ Node:     $NODE"
echo "  ✓ Metrics:  $METRICS"

# 3. SML Telegram Decoding via sml-inspect
echo ""
echo "[3/5] Polling binary SML telegram and decoding with sml-inspect..."
TMP_SML="$work/telegram.bin"
go build -o "$work/sml-inspect" ./cmd/sml-inspect
DECODED_OUTPUT=""
for attempt in {1..5}; do
  for endpoint in node_data.json data.json; do
    if bridge_curl -fsS "http://${BRIDGE_IP}/${endpoint}?node_id=${NODE_ID}" -o "$TMP_SML" &&
       DECODED_OUTPUT=$("$work/sml-inspect" -file "$TMP_SML" -json 2>/dev/null); then
      break 2
    fi
  done
  sleep 1
done
if [[ -z "$DECODED_OUTPUT" ]]; then
  echo "No decodable SML telegram from the bridge" >&2
  exit 1
fi
IDENTITY=$(jq -er '
  [ .[] | select(.Name == "meter_serial" or .Name == "server_id" or .Name == "device_id")
    | .Raw | strings | select(length > 0) ] | first // empty' <<< "$DECODED_OUTPUT")
[[ -n "$IDENTITY" ]] || { echo "SML telegram has no meter identifier" >&2; exit 1; }
echo "  ✓ SML telegram decoded from $endpoint; meter identifier $IDENTITY"

# 4. Live WebSocket Push Stream Test
echo ""
echo "[4/5] Testing live acquisition (--mode push, --ws-idle-timeout 5s, --interval 3s, --reconnect-delay 100ms)..."
go build -o "$work/bot" ./cmd/tibber-pulse-bot

# Require the process to survive the sample window and to stop cleanly on TERM.
run_for() {
  python3 - "$@" <<'PYRUN'
import subprocess
import sys

duration = int(sys.argv[1])
with subprocess.Popen(sys.argv[2:]) as proc:
    try:
        proc.wait(timeout=duration)
    except subprocess.TimeoutExpired:
        proc.terminate()
        try:
            sys.exit(proc.wait(timeout=8))
        except subprocess.TimeoutExpired:
            proc.kill()
            sys.exit("Bot did not shut down in time")
    sys.exit(f"Bot exited during the sample window (status {proc.returncode})")
PYRUN
}
check_transport() {
  local label=$1 logfile=$2
  if grep -Fq 'switching to poll mode' "$logfile"; then
    if [[ "${LIVE_TEST_REQUIRE_PUSH:-}" == 1 ]]; then
      echo "  ✗ $label switched to HTTP polling (LIVE_TEST_REQUIRE_PUSH=1)." >&2
      return 1
    fi
    echo "  ! $label used the HTTP polling fallback"
  elif grep -Fq 'ws: published first SML telegram' "$logfile"; then
    echo "  ✓ $label published a WebSocket telegram"
  else
    echo "  ✗ $label had no confirmed acquisition transport" >&2
    return 1
  fi
}
PUSH_LOG="$work/stdout-bot.log"
run_for 12 "$work/bot" --pulse-host "$BRIDGE_IP" --pulse-node "$NODE_ID" \
  --mode push -v --ws-idle-timeout 5s --interval 3s --reconnect-delay 100ms >"$PUSH_LOG" 2>&1 || { tail -n 5 "$PUSH_LOG" >&2; exit 1; }

TELEGRAM_COUNT=$(grep -cF 'readings)' "$PUSH_LOG" || true)
if [[ $TELEGRAM_COUNT -eq 0 ]]; then
  echo "  ✗ No telegram received in 12 seconds" >&2
  tail -n 5 "$PUSH_LOG" >&2
  exit 1
fi
echo "  ✓ Received $TELEGRAM_COUNT telegram(s) in 12 seconds"
check_transport "Stdout run" "$PUSH_LOG"
SAMPLE=$(grep -m1 'power_total' "$PUSH_LOG" | tr -d ' ' || true)
if [[ -n "$SAMPLE" ]]; then
  echo "  ✓ Sample reading: $SAMPLE"
else
  echo "  ! No power_total in the telegrams (meter PIN not entered?)"
fi

if grep -q 'bridge:' "$PUSH_LOG"; then
  echo "  ✓ Diagnostics:    $(grep -m1 'bridge:' "$PUSH_LOG")"
fi

# 5. Optional MQTT round-trip. Uses its own topic/discovery prefix and client id
# so it never kicks the production bot off the broker or flips the production
# availability topic to offline in Home Assistant.
echo ""
echo "[5/5] MQTT round-trip against ${MQTT_HOST}..."
LT_PREFIX="tibber-livetest/${work##*/}/pulse"
LT_DISCOVERY="tibber-livetest/${work##*/}/homeassistant"
# Skipping is explicit: AGENTS.md's verification protocol requires the MQTT
# round-trip, so an unavailable broker fails the run unless the operator opts
# out with LIVE_TEST_SKIP_MQTT=1 (and then must not tick the $live-test gate).
MQTT_SKIPPED=""
if [[ "${LIVE_TEST_SKIP_MQTT:-}" == 1 ]]; then
  MQTT_SKIPPED="LIVE_TEST_SKIP_MQTT=1"
elif ! command -v mosquitto_pub >/dev/null 2>&1 || ! command -v mosquitto_sub >/dev/null 2>&1; then
  echo "  ✗ mosquitto_pub/mosquitto_sub not installed (set LIVE_TEST_SKIP_MQTT=1 to skip)" >&2
  exit 1
# A plain publish proves the broker accepts connections on any broker, unlike
# reading $SYS topics, which may be disabled or ACL-blocked.
elif ! timeout 5 mosquitto_pub -h "$MQTT_HOST" -t "${LT_PREFIX}/probe" -n >/dev/null 2>&1; then
  echo "  ✗ broker ${MQTT_HOST} not reachable (set LIVE_TEST_SKIP_MQTT=1 to skip)" >&2
  exit 1
fi
if [[ -n "$MQTT_SKIPPED" ]]; then
  echo "  - skipped ($MQTT_SKIPPED)"
else
  MQTT_LOG="$work/mqtt.log"
  mosquitto_sub -h "$MQTT_HOST" -v -W 25 \
    -t "${LT_PREFIX}/#" -t "${LT_DISCOVERY}/+/+/config" >"$MQTT_LOG" 2>/dev/null &
  SUB_PID=$!
  sleep 1
  MQTT_FAIL=0
  run_for 15 "$work/bot" \
    --pulse-host "$BRIDGE_IP" --pulse-node "$NODE_ID" \
    --mode push -v --ws-idle-timeout 5s --interval 3s \
    --mqtt-host "$MQTT_HOST" --mqtt-topic "$LT_PREFIX" \
    --mqtt-client-id "tibber-pulse-bot-livetest-$$" \
    --metrics-interval 2s --ha-discovery --ha-discovery-prefix "$LT_DISCOVERY" --quiet > "$work/mqtt-bot.log" 2>&1 || { tail -n 5 "$work/mqtt-bot.log" >&2; MQTT_FAIL=1; }
  check_transport "MQTT run" "$work/mqtt-bot.log" || MQTT_FAIL=1
  wait "$SUB_PID" 2>/dev/null || true

  check() { grep -qE "$1" "$MQTT_LOG" && echo "  ✓ $2" || { echo "  ✗ $2" >&2; MQTT_FAIL=1; }; }
  payloads() {
    awk -v topic="$LT_PREFIX/$1" '$1 == topic {sub(/^[^ ]+ /, ""); print}' "$MQTT_LOG"
  }
  if payloads readings | jq -es 'any(.[]; any(..; type == "number"))' >/dev/null; then
    echo "  ✓ Readings JSON with a numeric meter reading"
  else
    echo "  ✗ Missing numeric meter reading" >&2
    MQTT_FAIL=1
  fi
  if payloads diagnostics |
     jq -es 'any(.[]; (.wifi_rssi | type) == "number" and (.bridge_available | type) == "boolean"
       and ([.bridge_battery_voltage, .bridge_temperature, .meter_link_rssi, .corrupt_readings] | any(type == "number")))' >/dev/null; then
    echo "  ✓ Diagnostics JSON with WiFi, node and meter diagnostics"
  else
    echo "  ✗ Missing or incomplete diagnostics JSON" >&2
    MQTT_FAIL=1
  fi
  check "^${LT_PREFIX}/status online" "availability topic went online"
  check "^${LT_PREFIX}/status offline" "availability topic went offline on shutdown"
  check "^${LT_DISCOVERY}/.*\"availability_topic\":\"${LT_PREFIX}/status\"" "discovery configs carry availability_topic"

  # Clear the retained test topics again.
  if command -v mosquitto_pub >/dev/null 2>&1; then
    for t in "${LT_PREFIX}/status" $(grep -oE "^${LT_DISCOVERY}/[^ ]+/config" "$MQTT_LOG" | sort -u); do
      mosquitto_pub -h "$MQTT_HOST" -r -n -t "$t" || true
    done
  fi
  rm -f "$MQTT_LOG"
  [[ $MQTT_FAIL -eq 0 ]] || exit 1
fi

# Summary
echo ""
echo "==================================================================="
if [[ -n "$MQTT_SKIPPED" ]]; then
  echo "✓ BRIDGE TESTS PASSED AGAINST $BRIDGE_IP — MQTT round-trip SKIPPED"
  echo "  (not sufficient for the \$live-test merge gate)"
else
  echo "✓ ALL LIVE TESTS COMPLETED SUCCESSFULLY AGAINST $BRIDGE_IP"
fi
echo "==================================================================="
