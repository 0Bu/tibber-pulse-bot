# Reference

## Acquisition Modes

- **`push` (default):** Connects to `ws://<bridge>/ws` (~2–4 s cadence per meter telegram) and reconnects silently on routine 30–60 s bridge TCP drops (`-v` logs reconnects). Falls back to HTTP polling on HTTP 404 or when no usable SML telegram arrives within the startup probe (≤15 s) or `--ws-idle-timeout` (`0` disables timed probes) and HTTP returns decodable readings. Stops on HTTP 401/403.
- **`poll`:** Polls `http://<bridge>/node_data.json?node_id=N` (legacy fallback `/data.json?node_id=N`) every `--interval`. Endpoint selection is cached only after decoding valid readings.

## CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--pulse-host` | (required) | Bridge IP/hostname for local HTTP/WS access (explicit TLS URLs rejected) |
| `--pulse-password` | `$TIBBER_PULSE_PASSWORD` | Bridge admin password |
| `--pulse-node` | `1` | Bridge node ID (node metrics and poll mode) |
| `--mode` | `push` | Acquisition mode: `push` (WebSocket) or `poll` (HTTP) |
| `--interval` | `10s` | Poll interval (poll mode and push→poll fallback; positive in poll mode, `10s` fallback otherwise) |
| `--ws-idle-timeout` | `60s` | Probe HTTP polling when no usable SML telegram arrives (`0` disables timed probes) |
| `--reconnect-delay` | `100ms` | Delay before reconnecting after WS drop |
| `--mqtt-host` | (empty → stdout) | MQTT broker host |
| `--mqtt-port` | `1883` | MQTT broker port |
| `--mqtt-topic` | `tibber/pulse` | MQTT publication prefix. Use `/` for `/readings`, `/diagnostics` and `/status`. Wildcards (`+`, `#`) are invalid. |
| `--mqtt-client-id` | `tibber-pulse-bot` | MQTT client ID |
| `--quiet` | `false` | Suppress per-update stdout line when `--mqtt-host` is set |
| `-v` | `false` | Log every WS reconnect |
| `--ha-discovery` | `false` | Publish Home Assistant MQTT Discovery configs |
| `--ha-discovery-prefix` | `homeassistant` | HA discovery topic prefix. When discovery is enabled, the prefix must remain nonempty after trailing slashes are removed and cannot contain `+` or `#`. |
| `--metrics-interval` | `60s` | Bridge diagnostics poll interval (`0` disables) |
| `--expire-after` | `0` (auto) | HA `expire_after` seconds for readings (`0`: 30 s push / `max(30, 3×--interval)` poll and fallback; `>0`: seconds; `<0`: disabled); diagnostics use `max(3×--metrics-interval, readings)` |
| `--version` | `false` | Print version and exit |

## MQTT Topics & Payloads

All live state uses shared JSON documents (no per-value state topics):

- `<topic-prefix>/readings` (non-retained): one JSON object per SML telegram.
- `<topic-prefix>/diagnostics` (non-retained): bridge health JSON every `--metrics-interval` from `/node_metrics.json` (legacy `/metrics.json`), `/nodes.json`, and `/status.json` when at least one field is available.
- `<topic-prefix>/status` (retained): `online` on connect/reconnect, `offline` on clean shutdown and via MQTT Last Will.

**Readings fields (`<topic-prefix>/readings`):**
- Power / energy: `power_total`, `power_l1`/`l2`/`l3` [W]; `energy_import_total`, `energy_export_total`, `energy_import_t1`/`t2`, `energy_export_t1`/`t2` [Wh]
- Grid: `voltage_l1`/`l2`/`l3` [V]; `current_l1`/`l2`/`l3` [A]; `frequency` [Hz]
- Identity: `manufacturer` (3-char ASCII, e.g. `LGZ`), `meter_serial` (FNN serial e.g. `LGZ-81199038`, or topic-scoped ID), `server_id` (`1-0:96.1.0*255` or SML header hex), `device_id` (`1-0:0.0.9*255`)
- Unknown OBIS codes: nested under `obis`, e.g. `{"obis":{"1-0:96.50.1*1":7}}`.

**Diagnostics fields (`<topic-prefix>/diagnostics`):**
- `bridge_available` (bool), `last_data_age` [s], `meter_link_rssi` [dBm], `wifi_rssi` [dBm], `bridge_battery_voltage` [V], `bridge_temperature` [°C], `corrupt_readings` (cumulative counter).

## Home Assistant Discovery

- Enabled via `--ha-discovery`. Publishes retained entity configs under `<ha-discovery-prefix>` once a meter is identified; readings and diagnostics share one HA device (`Tibber Pulse <serial>`, diagnostics under `entity_category: diagnostic`).
- Every entity binds `availability_topic: <topic-prefix>/status` and `expire_after` (per `--expire-after`).
- `energy_import_total` and `energy_export_total` carry `device_class: energy` and `state_class: total_increasing` (Wh) for the HA Energy dashboard; newly observed EDL40 sensors announce dynamically without restart.
- Multiple bridges on one broker require distinct, stable `--mqtt-topic` prefixes.

## Output & Deployment Notes

- **Stdout:** Without `--mqtt-host`, prints multi-line blocks; with `--mqtt-host`, prints one compact plain-text line per telegram (`--quiet` suppresses).
- **Build image from source:** `docker build -t tibber-pulse-bot .`
- **Poll mode CLI:** `tibber-pulse-bot --mode poll --interval 10s --pulse-host 192.168.107.118 --pulse-password XXXX-XXXX --mqtt-host 192.168.1.27`
- **Multi-meter Compose:** Use separate env files with distinct `MQTT_TOPIC` and project names (`docker compose -p house --env-file .env.house up -d`), and unique `MQTT_CLIENT_ID` values across hosts (1–23 ASCII alphanumerics for strict MQTT 3.1.1 brokers).
