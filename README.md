# tibber-pulse-bot

Reads SML 1.04 meter telegrams from a local Tibber Pulse Bridge (`ws://<bridge>/ws` live push with automatic HTTP `/node_data.json` / legacy `/data.json` poll fallback), decodes FNN manufacturer/serial metadata, and publishes JSON readings and bridge diagnostics to MQTT (or stdout) with optional Home Assistant MQTT Discovery. Single static distroless Go binary (~9 MB).

Requires `webserver_force_enable` (`param 39`) enabled on the bridge — see [Bridge Setup (`docs/BRIDGE.md`)](docs/BRIDGE.md).

## Quickstart

Docker (published digest, updated by Renovate):

```bash
docker run --rm -e TIBBER_PULSE_PASSWORD=XXXX-XXXX \
  ghcr.io/0bu/tibber-pulse-bot:1.0.60@sha256:51b291bd4137da02f114137c8718f6a3ef7959d01d8f56008d09120784405104 \
  --pulse-host 192.168.107.118 --mqtt-host 192.168.1.27
```

Docker Compose:

```bash
cp .env.example .env && $EDITOR .env
docker compose up -d
```

Binary:

```bash
go build -o tibber-pulse-bot ./cmd/tibber-pulse-bot
./tibber-pulse-bot --pulse-host 192.168.107.118 --pulse-password XXXX-XXXX --mqtt-host 192.168.1.27
```

Helm:

```bash
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 --set pulse.existingSecret=tibber-pulse \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

## Documentation

- [Reference (`docs/REFERENCE.md`)](docs/REFERENCE.md) — CLI flags, acquisition modes, MQTT schema, Home Assistant discovery & Compose multi-meter setup
- [Bridge Setup (`docs/BRIDGE.md`)](docs/BRIDGE.md) — enabling `webserver_force_enable` (`param 39`) and meter PIN / EDL40 scope
- [Helm Chart (`chart/README.md`)](chart/README.md) — Kubernetes install, secret modes & chart values

## License

[MIT](LICENSE)
