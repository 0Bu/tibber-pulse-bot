#!/usr/bin/env bash
# Exercise both live-test subprocess checks without a bridge, Go build or broker.
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH"
export LIVE_TEST_SKIP_MQTT=0

curl() {
  cat >/dev/null  # consume curl's config on stdin
  case " $* " in
    *" -w "*) echo 200 ;;
    *"/status.json"*) echo '{"wifi_status":{"rssi":-60}}' ;;
    *"/nodes.json"*) echo '{"node_id":1,"available":true}' ;;
    *"/node_metrics.json"*) echo '{"node":{"node_id":2,"temperature":35}}' ;;
    *"/metrics.json"*) echo '{"node_status":{"temperature":22}}' ;;
    *"/node_data.json"*) : ;;
    *) return 1 ;;
  esac
}
go() {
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
  echo "$prefix/diagnostics" '{"bridge_available":true,"wifi_rssi":-60,"bridge_temperature":22}'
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
  LIVE_TEST_REQUIRE_PUSH=$strict STDOUT_TRANSPORT=$stdout_transport MQTT_TRANSPORT=$mqtt_transport \
    bash .agents/skills/live-test/scripts/run_live_test.sh localhost placeholder > "$tmp/log" 2>&1 || result=$?
  if [[ $result != "$want" ]]; then
    cat "$tmp/log" >&2
    echo "strict=$strict stdout=$stdout_transport mqtt=$mqtt_transport: expected $want, got $result" >&2
    exit 1
  fi
  grep -Fq 'Metrics:  {"temperature":22}' "$tmp/log"
}

check 1 push push 0
check 1 poll push 1
check 1 push poll 1
check 1 push unknown 1
check 1 push mixed 1
check 0 push poll 0
echo "Live-test transport checks passed."
