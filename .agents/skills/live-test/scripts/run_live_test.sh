#!/usr/bin/env bash
# run_live_test.sh — Automated live verification against Tibber Pulse Bridge
set -euo pipefail

BRIDGE_IP="${1:-${TIBBER_PULSE_HOST:-192.168.107.118}}"
PASSWORD="${2:-${TIBBER_PULSE_PASSWORD:-}}"
NODE_ID="${3:-1}"
MQTT_HOST="${4:-${MQTT_HOST:-192.168.1.27}}"
MOSQUITTO_IMAGE="${LIVE_TEST_MOSQUITTO_IMAGE:-eclipse-mosquitto:2}"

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
work=$(mktemp -d "${TMPDIR:-/tmp}/tibber.XXXXXXXXXXXX")
MQTT_SUB_CONTAINER=""
cleanup() {
  if [[ -n "$MQTT_SUB_CONTAINER" ]]; then
    docker rm -f "$MQTT_SUB_CONTAINER" >/dev/null 2>&1 || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT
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
echo "[2/5] Querying bridge diagnostics and capturing HTTP meter data..."
# Use the same node selection, typed fields and fallback rules as the bot.
TMP_SML="$work/telegram.bin"
LIVE_TEST_BRIDGE_HOST="$BRIDGE_IP" LIVE_TEST_NODE_ID="$NODE_ID" LIVE_TEST_SML_CAPTURE="$TMP_SML" \
  go test -count=1 -v ./.agents/skills/live-test/scripts

# 3. SML Telegram Decoding via sml-inspect
echo ""
echo "[3/5] Decoding the HTTP capture with sml-inspect..."
go build -o "$work/sml-inspect" ./cmd/sml-inspect
DECODED_OUTPUT=$("$work/sml-inspect" -file "$TMP_SML" -json)
IDENTITY=$(jq -er '
  [ .[] | select(.Name == "meter_serial" or .Name == "server_id" or .Name == "device_id")
    | .Raw | strings | select(length > 0) ] | first // empty' <<< "$DECODED_OUTPUT")
[[ -n "$IDENTITY" ]] || { echo "SML telegram has no meter identifier" >&2; exit 1; }
echo "  ✓ HTTP meter data decoded; meter identifier $IDENTITY"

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
# Strict MQTT 3.1.1 brokers accept 1–23 ASCII alphanumerics. Give every
# participant a distinct ID using the random suffix for this test run.
LT_CLIENT="lt${work##*.}"
# Skipping is explicit: AGENTS.md's verification protocol requires the MQTT
# round-trip, so an unavailable broker fails the run unless the operator opts
# out with LIVE_TEST_SKIP_MQTT=1 (and then must not tick the $live-test gate).
MQTT_SKIPPED=""
if [[ "${LIVE_TEST_SKIP_MQTT:-}" == 1 ]]; then
  MQTT_SKIPPED="LIVE_TEST_SKIP_MQTT=1"
elif ! command -v docker >/dev/null 2>&1; then
  echo "  ✗ docker not installed (required for ${MOSQUITTO_IMAGE}; set LIVE_TEST_SKIP_MQTT=1 to skip)" >&2
  exit 1
elif ! docker info >/dev/null 2>&1; then
  echo "  ✗ docker daemon not reachable (start Docker/Colima; set LIVE_TEST_SKIP_MQTT=1 to skip)" >&2
  exit 1
else
  if ! docker image inspect "$MOSQUITTO_IMAGE" >/dev/null 2>&1; then
    docker pull -q "$MOSQUITTO_IMAGE" >/dev/null
  fi
  # A plain publish proves the broker accepts connections on any broker, unlike
  # reading $SYS topics, which may be disabled or ACL-blocked.
  if ! timeout 10 docker run --rm --entrypoint mosquitto_pub "$MOSQUITTO_IMAGE" \
    -h "$MQTT_HOST" -i "${LT_CLIENT}Probe" -t "${LT_PREFIX}/probe" -n >/dev/null 2>&1; then
    echo "  ✗ broker ${MQTT_HOST} not reachable via ${MOSQUITTO_IMAGE} (set LIVE_TEST_SKIP_MQTT=1 to skip)" >&2
    exit 1
  fi
fi
if [[ -n "$MQTT_SKIPPED" ]]; then
  echo "  - skipped ($MQTT_SKIPPED)"
else
  MQTT_LOG="$work/mqtt.log"
  MQTT_SUB_CONTAINER="${LT_CLIENT}Sub"
  docker run --rm --name "$MQTT_SUB_CONTAINER" --entrypoint mosquitto_sub "$MOSQUITTO_IMAGE" \
    -h "$MQTT_HOST" -i "${LT_CLIENT}Sub" -v -W 25 \
    -t "${LT_PREFIX}/#" -t "${LT_DISCOVERY}/+/+/config" >"$MQTT_LOG" 2>/dev/null &
  SUB_PID=$!
  sleep 2
  MQTT_FAIL=0
  run_for 15 "$work/bot" \
    --pulse-host "$BRIDGE_IP" --pulse-node "$NODE_ID" \
    --mode push -v --ws-idle-timeout 5s --interval 3s \
    --mqtt-host "$MQTT_HOST" --mqtt-topic "$LT_PREFIX" \
    --mqtt-client-id "${LT_CLIENT}Bot" \
    --metrics-interval 2s --ha-discovery --ha-discovery-prefix "$LT_DISCOVERY" --quiet > "$work/mqtt-bot.log" 2>&1 || { tail -n 5 "$work/mqtt-bot.log" >&2; MQTT_FAIL=1; }
  check_transport "MQTT run" "$work/mqtt-bot.log" || MQTT_FAIL=1
  wait "$SUB_PID" 2>/dev/null || true
  MQTT_SUB_CONTAINER=""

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
     jq -es 'def integer: type == "number" and isfinite and floor == .;
       any(.[]; (.wifi_rssi | integer) and (.bridge_available | type) == "boolean"
       and (([.bridge_battery_voltage, .bridge_temperature, .meter_link_rssi] | any(type == "number" and isfinite))
         or (.corrupt_readings | integer)))' >/dev/null; then
    echo "  ✓ Diagnostics JSON with WiFi, node and meter diagnostics"
  else
    echo "  ✗ Missing or incomplete diagnostics JSON" >&2
    MQTT_FAIL=1
  fi
  check "^${LT_PREFIX}/status online" "availability topic went online"
  check "^${LT_PREFIX}/status offline" "availability topic went offline on shutdown"
  check "^${LT_DISCOVERY}/.*\"availability_topic\":\"${LT_PREFIX}/status\"" "discovery configs carry availability_topic"

  # Clear the retained test topics again.
  for t in "${LT_PREFIX}/status" $(grep -oE "^${LT_DISCOVERY}/[^ ]+/config" "$MQTT_LOG" | sort -u); do
    docker run --rm --entrypoint mosquitto_pub "$MOSQUITTO_IMAGE" \
      -h "$MQTT_HOST" -i "${LT_CLIENT}Clean" -r -n -t "$t" || true
  done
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
