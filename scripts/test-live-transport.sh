#!/usr/bin/env bash
# Exercise the live diagnostics preflight and both bot subprocess checks.
set -euo pipefail

tmp=$(mktemp -d)
# The preflight uses actual bridge API responses; timed bot processes and
# the MQTT subscriber are represented by their output in these shell cases.
python3 - "$tmp" <<'BRIDGE' &
import pathlib, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlsplit

root = pathlib.Path(sys.argv[1])
class Bridge(BaseHTTPRequestHandler):
    def do_GET(self):
        path = urlsplit(self.path).path
        if path not in ("/status.json", "/nodes.json", "/node_metrics.json", "/metrics.json"):
            self.send_error(404)
            return
        response = root / path[1:]
        status_file = response.with_suffix(".status")
        self.send_response(int(status_file.read_text()) if status_file.exists() else 200)
        self.end_headers()
        self.wfile.write(response.read_bytes())

    def log_message(self, *args):
        pass

server = HTTPServer(("127.0.0.1", 0), Bridge)
(root / "port").write_text(str(server.server_port))
server.serve_forever()
BRIDGE
bridge_pid=$!
trap 'kill "$bridge_pid" 2>/dev/null || true; wait "$bridge_pid" 2>/dev/null || true; rm -rf "$tmp"' EXIT
for _ in {1..100}; do
  [[ -s "$tmp/port" ]] && break
  sleep 0.05
done
bridge_host="127.0.0.1:$(cat "$tmp/port")"
export PATH="$tmp:$PATH"
export LIVE_TEST_SKIP_MQTT=0
LIVE_STATUS='{"wifi_status":{"rssi":-60}}'
LIVE_NODES='{"node_id":1,"available":true}'
MODERN_METRICS='{"node":{"node_id":2,"temperature":35}}'
LEGACY_METRICS='{"node_status":{"temperature":22}}'
MODERN_HTTP=200 LEGACY_HTTP=200
export MQTT_DIAGNOSTICS='{"bridge_available":true,"wifi_rssi":-60,"bridge_temperature":22}'

curl() {
  cat >/dev/null  # consume curl's config on stdin
  case " $* " in
    *" -w "*) echo 200 ;;
    *"/node_data.json"*) : ;;
    *) return 1 ;;
  esac
}
go() {
  if [[ $1 == test ]]; then command go "$@"; return; fi
  [[ $1 == build && $2 == -o ]] || return 1
  if [[ $3 == */sml-inspect ]]; then
    cat > "$3" <<'INSPECT'
#!/bin/sh
echo '[{"Name":"server_id","Raw":"fixture-meter"}]'
INSPECT
    chmod +x "$3"
  fi
}
python3() {
  # Stand in for run_for's timed bot subprocess. Its arguments still come
  # from the real script, including the verbosity required for confirmation.
  local transport=$STDOUT_TRANSPORT
  [[ " $* " != *" --mqtt-host "* ]] || transport=$MQTT_TRANSPORT
  echo '--- meter (2 readings) ---'
  if [[ $transport != unknown && $transport != poll && " $* " == *" -v "* ]]; then
    echo 'ws: published first SML telegram'
  fi
  if [[ $transport == poll || $transport == mixed ]]; then
    echo 'switching to poll mode'
  fi
}
mosquitto_sub() {
  local prefix discovery
  while (( $# )); do
    if [[ $1 != -t ]]; then shift; continue; fi
    case $2 in */pulse/#) prefix=${2%/#} ;; *) discovery=${2%/+/+/config} ;; esac
    shift 2
  done
  echo "$prefix/status online"
  echo "$prefix/readings" '{"power_total":-1}'
  echo "$prefix/diagnostics" "$MQTT_DIAGNOSTICS"
  printf '%s/sensor/example/config {"availability_topic":"%s/status"}\n' "$discovery" "$prefix"
  echo "$prefix/status offline"
}
sleep() { :; }
export -f curl go python3 mosquitto_sub sleep
# timeout starts the publisher as an external command.
printf '#!/bin/sh\nexit 0\n' > "$tmp/mosquitto_pub"
chmod +x "$tmp/mosquitto_pub"

check() {
  local strict=$1 stdout_transport=$2 mqtt_transport=$3 want=$4 result=0
  printf '%s' "$LIVE_STATUS" > "$tmp/status.json"
  printf '%s' "$LIVE_NODES" > "$tmp/nodes.json"
  printf '%s' "$MODERN_METRICS" > "$tmp/node_metrics.json"
  printf '%s' "$LEGACY_METRICS" > "$tmp/metrics.json"
  printf '%s' "$MODERN_HTTP" > "$tmp/node_metrics.status"
  printf '%s' "$LEGACY_HTTP" > "$tmp/metrics.status"
  LIVE_TEST_REQUIRE_PUSH=$strict STDOUT_TRANSPORT=$stdout_transport MQTT_TRANSPORT=$mqtt_transport \
    bash .agents/skills/live-test/scripts/run_live_test.sh "$bridge_host" placeholder > "$tmp/log" 2>&1 || result=$?
  if [[ $result != "$want" ]]; then
    cat "$tmp/log" >&2
    echo "strict=$strict stdout=$stdout_transport mqtt=$mqtt_transport: expected $want, got $result" >&2
    exit 1
  fi
  grep -Fq "${5:-$default_metrics}" "$tmp/log" || { cat "$tmp/log" >&2; return 1; }
}

default_metrics='Metrics:  {"temperature":22}'
check 1 push push 0
check 1 poll push 1
check 1 push poll 1
check 1 push unknown 1
check 1 push mixed 1
check 0 push poll 0
# Modern/legacy aliases and optional counter sections match the bridge client.
MODERN_METRICS='{"node":{"node_id":1,"battery_voltage":"n/a","node_battery_voltage":3}}' LEGACY_HTTP=404 \
  check 1 push push 0 'Metrics:  {"battery_voltage":3}'
MODERN_METRICS='{"node":{"node_id":1,"temperature":0},"ir":"n/a","hub":{"meter_corrupt_reading_count_recv":0}}' \
  LIVE_NODES='["n/a",{"node_id":2,"available":"n/a"},{"node_id":1,"available":false}]' LEGACY_HTTP=404 \
  check 1 push push 0 'Metrics:  {"temperature":0,"corrupt_readings":0}'
MODERN_HTTP=404 LEGACY_METRICS='{"node_status":{"node_temperature":0},"hub_attachments":{"meter_corrupt_reading_count_recv":3}}' \
  LIVE_NODES='{"available":false}' check 1 push push 0 'Metrics:  {"temperature":0,"corrupt_readings":3}'
MODERN_METRICS='{"node":{"node_id":1},"hub":{"meter_corrupt_reading_count_recv":1.5,"meter_corrupt_reading_count_received_delta":12}}' LEGACY_HTTP=404 \
  check 1 push push 1 'No supported bridge metrics received'
MODERN_METRICS='{"node":{"node_id":2,"temperature":35}}' LEGACY_HTTP=404 \
  check 1 push push 1 'No supported bridge metrics received'
MODERN_METRICS='{"node":{"node_id":1,"temperature":35}} {}' LEGACY_HTTP=404 \
  check 1 push push 1 'No supported bridge metrics received'
MODERN_METRICS='{"node":{"node_id":1,"temperature":20,"battery_voltage":"n/a"}}' \
  LEGACY_METRICS='{"node_status":{"node_temperature":30}}' check 1 push push 0 'Metrics:  {"temperature":30}'
MODERN_METRICS='{"node":{"node_id":1,"temperature":20,"battery_voltage":"n/a"}}' LEGACY_HTTP=404 \
  check 1 push push 0 'Metrics:  {"temperature":20}'
MODERN_METRICS='{"node_id":1.0,"temperature":20}' LEGACY_HTTP=404 check 1 push push 1 'No supported bridge metrics received'
MODERN_METRICS='{"ir":{"invalid_meter_readings_count":9223372036854775808}}' LEGACY_HTTP=404 \
  check 1 push push 1 'No supported bridge metrics received'
MODERN_HTTP=403 check 1 push push 1 'HTTP 403'
LIVE_STATUS='{"wifi_status":{"rssi":-60.5}}' check 1 push push 1 'WiFi status:'
MQTT_DIAGNOSTICS='{"wifi_rssi":0,"bridge_available":false,"corrupt_readings":0}' check 1 push push 0
MQTT_DIAGNOSTICS='{"wifi_rssi":0,"bridge_available":false,"corrupt_readings":1.5}' \
  check 1 push push 1 'Missing or incomplete diagnostics JSON'
echo "Live-test transport checks passed."
