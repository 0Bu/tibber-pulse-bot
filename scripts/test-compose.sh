#!/usr/bin/env bash
# The rendered service contract can be verified without a running Docker daemon.
set -euo pipefail

if docker compose version >/dev/null 2>&1; then
  compose=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
  compose=(docker-compose)
else
  echo "docker compose or docker-compose is required" >&2
  exit 1
fi

unset COMPOSE_PROJECT_NAME MQTT_CLIENT_ID MQTT_TOPIC
check_project() {
  local project=$1 client=$2 topic=$3
  "${compose[@]}" -p "$project" --env-file .env.example config --format json |
    jq -e --arg client "$client" --arg topic "$topic" '
      .services["tibber-pulse-bot"] |
      .container_name == null and
      (.command | index("--mqtt-client-id=" + $client) != null) and
      (.command | index("--mqtt-topic=" + $topic) != null)
    ' >/dev/null
}

MQTT_TOPIC= check_project house house tibber/pulse
MQTT_TOPIC=meters/garage check_project garage garage meters/garage
MQTT_CLIENT_ID=meterGarage1 check_project garage meterGarage1 tibber/pulse
"${compose[@]}" --env-file .env.example config --format json |
  jq -e '
    .services["tibber-pulse-bot"] |
    .container_name == null and
    any(.command[]; test("^--mqtt-client-id=.+$"))
  ' >/dev/null
echo "Compose project checks passed"
