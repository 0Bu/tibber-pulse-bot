#!/usr/bin/env bash
# Exercise the HTTP preflight, SML inspection and both bot subprocess checks.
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
        if path not in ("/status.json", "/nodes.json", "/node_metrics.json", "/metrics.json", "/node_data.json", "/data.json"):
            self.send_error(404)
            return
        response = root / path[1:]
        status_file = response.with_suffix(".status")
        statuses = status_file.read_text().split() if status_file.exists() else ["200"]
        if len(statuses) > 1:
            status_file.write_text(" ".join(statuses[1:]))
        if path in ("/node_data.json", "/data.json"):
            with (root / "poll.log").open("a") as log:
                print(path, file=log)
        self.send_response(int(statuses[0]))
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
fixture=internal/sml/testdata/power-minus-one.sml
MODERN_DATA="$fixture" LEGACY_DATA="$fixture"
MODERN_DATA_HTTP=200 LEGACY_DATA_HTTP=200
python3 - "$tmp" "$fixture" <<'PAYLOADS'
import pathlib, sys
root = pathlib.Path(sys.argv[1])
frame = pathlib.Path(sys.argv[2]).read_bytes()
(root / "hex.txt").write_text(frame.hex())
(root / "limit.sml").write_bytes(frame.ljust(1024 * 1024, b"\0"))
(root / "oversized.sml").write_bytes(frame.ljust(1024 * 1024 + 1, b"\0"))
PAYLOADS
export TEST_INSPECT_BIN="$tmp/real-sml-inspect"
go build -o "$TEST_INSPECT_BIN" ./cmd/sml-inspect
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
    if [[ -n "${EXPECTED_CAPTURE:-}" ]]; then
      cmp "$EXPECTED_CAPTURE" "${3%/*}/telegram.bin" || return 1
    fi
    cp "$TEST_INSPECT_BIN" "$3"
  fi
}
export MQTT_ID_LOG="$tmp/mqtt-ids"
record_id() {
  local role=$1 option=$2
  shift 2
  while (( $# )) && [[ $1 != "$option" ]]; do shift; done
  printf '%s %s %s\n' "$test_run" "$role" "${2:-}" >> "$MQTT_ID_LOG"
}
python3() {
  # Stand in for run_for's timed bot subprocess. Its arguments still come
  # from the real script, including the verbosity required for confirmation.
  local transport=$STDOUT_TRANSPORT
  if [[ " $* " == *" --mqtt-host "* ]]; then
    transport=$MQTT_TRANSPORT
    record_id bot --mqtt-client-id "$@"
  fi
  echo '--- meter (2 readings) ---'
  if [[ $transport != unknown && $transport != poll && " $* " == *" -v "* ]]; then
    echo 'ws: published first SML telegram'
  fi
  if [[ $transport == poll || $transport == mixed ]]; then
    echo 'switching to poll mode'
  fi
}
sleep() { :; }
export -f curl go python3 sleep record_id
# timeout starts docker as an external command.
cat > "$tmp/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
subcmd=${1:-}
shift || true
case "$subcmd" in
  info|image|pull|rm) exit 0 ;;
  run) ;;
  *) echo "unexpected docker subcommand: $subcmd" >&2; exit 1 ;;
esac

entry=""
while (( $# )); do
  case "$1" in
    --rm) shift ;;
    --name) shift 2 ;;
    --entrypoint) entry=$2; shift 2 ;;
    -*) shift ;;
    *) shift; break ;;  # image name
  esac
done

client_id=""
args=("$@")
for (( idx=0; idx<${#args[@]}; idx++ )); do
  if [[ "${args[$idx]}" == "-i" && $((idx + 1)) -lt ${#args[@]} ]]; then
    client_id="${args[$((idx + 1))]}"
    break
  fi
done

case "$entry" in
  mosquitto_pub)
    if [[ " $* " == *" -r "* ]]; then role=cleanup; else role=probe; fi
    printf '%s %s %s\n' "$test_run" "$role" "$client_id" >> "$MQTT_ID_LOG"
    ;;
  mosquitto_sub)
    printf '%s %s %s\n' "$test_run" subscriber "$client_id" >> "$MQTT_ID_LOG"
    prefix="" discovery=""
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
    ;;
  *)
    echo "unexpected docker entrypoint: $entry" >&2
    exit 1
    ;;
esac
DOCKER
chmod +x "$tmp/docker"

export test_run=0
check() {
  local strict=$1 stdout_transport=$2 mqtt_transport=$3 want=$4 result=0
  test_run=$((test_run + 1))
  printf '%s' "$LIVE_STATUS" > "$tmp/status.json"
  printf '%s' "$LIVE_NODES" > "$tmp/nodes.json"
  printf '%s' "$MODERN_METRICS" > "$tmp/node_metrics.json"
  printf '%s' "$LEGACY_METRICS" > "$tmp/metrics.json"
  printf '%s' "$MODERN_HTTP" > "$tmp/node_metrics.status"
  printf '%s' "$LEGACY_HTTP" > "$tmp/metrics.status"
  cp "$MODERN_DATA" "$tmp/node_data.json"
  cp "$LEGACY_DATA" "$tmp/data.json"
  printf '%s' "$MODERN_DATA_HTTP" > "$tmp/node_data.status"
  printf '%s' "$LEGACY_DATA_HTTP" > "$tmp/data.status"
  : > "$tmp/poll.log"
  LIVE_TEST_REQUIRE_PUSH=$strict STDOUT_TRANSPORT=$stdout_transport MQTT_TRANSPORT=$mqtt_transport \
    bash .agents/skills/live-test/scripts/run_live_test.sh "$bridge_host" placeholder > "$tmp/log" 2>&1 || result=$?
  if [[ $result != "$want" ]]; then
    cat "$tmp/log" >&2
    echo "strict=$strict stdout=$stdout_transport mqtt=$mqtt_transport: expected $want, got $result" >&2
    exit 1
  fi
  grep -Fq "${5:-$default_metrics}" "$tmp/log" || { cat "$tmp/log" >&2; return 1; }
  if [[ -n "${EXPECTED_ROUTES:-}" && "$(paste -sd' ' "$tmp/poll.log")" != "$EXPECTED_ROUTES" ]]; then
    cat "$tmp/poll.log" >&2
    return 1
  fi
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
for denied in 401 403; do
  MODERN_DATA_HTTP=$denied EXPECTED_ROUTES=/node_data.json check 1 push push 1 "HTTP $denied"
done
MODERN_DATA_HTTP=404 EXPECTED_ROUTES='/node_data.json /data.json' \
  check 1 push push 0 'HTTP data: /data.json'
MODERN_DATA_HTTP='503 200' EXPECTED_ROUTES='/node_data.json /node_data.json' \
  check 1 push push 0 'HTTP data: /node_data.json'
MODERN_DATA="$tmp/hex.txt" EXPECTED_ROUTES='/node_data.json /data.json' \
  check 1 push push 0 'HTTP data: /data.json'
MODERN_DATA="$tmp/limit.sml" EXPECTED_CAPTURE="$tmp/limit.sml" EXPECTED_ROUTES=/node_data.json \
  check 1 push push 0 'HTTP data: /node_data.json (1048576 bytes'
MODERN_DATA="$tmp/oversized.sml" EXPECTED_CAPTURE="$fixture" EXPECTED_ROUTES='/node_data.json /data.json' \
  check 1 push push 0 'HTTP data: /data.json'
command python3 - "$MQTT_ID_LOG" <<'IDS'
import pathlib, re, sys

by_id = {}
for line in pathlib.Path(sys.argv[1]).read_text().splitlines():
    run, role, client_id = line.split(" ")
    assert re.fullmatch(r"[a-zA-Z0-9]{1,23}", client_id), (run, role, client_id)
    assert by_id.setdefault(client_id, (run, role)) == (run, role), client_id
assert {role for run, role in by_id.values() if run == "1"} == {"probe", "subscriber", "bot", "cleanup"}
IDS
echo "Live-test transport checks passed."
