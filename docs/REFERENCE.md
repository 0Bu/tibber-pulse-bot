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
- Identity: `manufacturer` (2–8 uppercase ASCII letters from the meter, e.g. `HAGER`, or a three-letter code decoded from its FNN server ID, e.g. `LGZ`), `meter_serial` (FNN serial e.g. `LGZ-81199038`, or topic-scoped ID), `server_id` (`1-0:96.1.0*255` or SML header hex), `device_id` (`1-0:0.0.9*255`)
- Unknown OBIS codes: nested under `obis`, e.g. `{"obis":{"1-0:96.50.1*1":7}}`.

The OBIS server ID takes precedence. If the list supplies only an equipment ID,
the bot adds the header as `server_id` when the two IDs match. With neither ID
in the list it uses the header and decodes its FNN serial if present.
Booleans, numeric zero and empty octet strings retain their JSON types.
Structured values such as `SML_Time` are omitted while scalar readings in the
same list are published.

**Diagnostics fields (`<topic-prefix>/diagnostics`):**
- `bridge_available` (bool), `last_data_age` [s], `meter_link_rssi` [dBm], `wifi_rssi` [dBm], `bridge_battery_voltage` [V], `bridge_temperature` [°C], `corrupt_readings` (cumulative counter).

## Home Assistant Discovery

`--ha-discovery` publishes retained configs under `<ha-discovery-prefix>`. Readings and diagnostics share one HA device, `Tibber Pulse <serial>`, with bridge health under Diagnostics. Each entity follows `<topic-prefix>/status` for availability. A negative `--expire-after` disables expiration, and `--metrics-interval 0` disables diagnostic expiration. Total import and export use Wh, `device_class: energy` and `state_class: total_increasing` for the Energy dashboard. Newly observed EDL40 sensors appear automatically.

HA checks `meter_serial` on each state update. FNN meters use their serial. Raw IDs are scoped to `--mqtt-topic`, so give each bridge a distinct, stable prefix. A single ID can identify a meter. A later confirmed server/device pair can create a new entity. If known IDs leave the owner unclear, MQTT readings continue and affected HA entities show `unknown`. A physical swap that reports only the same ID is undetectable until a different ID arrives. A missing measurement also yields `unknown`. Zero and false remain valid values.

**Upgrading raw-ID meters.** Allow MQTT `SUBSCRIBE` on `<ha-discovery-prefix>/+/+/config` and retained writes and deletions on the bot's own configs. To preserve an old entity ID, both its config and the retained `power_total` config must identify the same MQTT source and complete ID pair. Check Energy settings for newly created entities and device-based automations for the new raw-meter device ID.

**Clearing obsolete entities.** Unverified configs remain on the broker. After removing a verified `power_total` config, the bot can still remove its late sensors during the same MQTT session and with the same replacement meter. A restart or reconnect can leave an old sensor behind. Check the physical meter and the sensor's `state_topic`, back up the retained configs, then remove only confirmed obsolete entries. If an old template lacks the `meter_serial` check, remove the retired meter's configs before publishing its replacement's readings.

## Output & Deployment Notes

- **Stdout:** Without `--mqtt-host`, prints multi-line blocks; with `--mqtt-host`, prints one compact plain-text line per telegram (`--quiet` suppresses).
- **Build image from source:** `docker build -t tibber-pulse-bot .`
- **Poll mode CLI:** `tibber-pulse-bot --mode poll --interval 10s --pulse-host 192.168.107.118 --pulse-password XXXX-XXXX --mqtt-host 192.168.1.27`
- **Multi-meter Compose:** Use separate env files with distinct `MQTT_TOPIC` and project names (`docker compose -p house --env-file .env.house up -d`), and unique `MQTT_CLIENT_ID` values across hosts (1–23 ASCII alphanumerics for strict MQTT 3.1.1 brokers).

For version 1.0.48, the published amd64 and arm64 images record source commit `0f0a6c729d28`. The Git tag `v1.0.48` resolves to `b413a09a147c`. Both commits contain the same Git tree, `c3925c98fd8f`. [Image source commit](https://github.com/0Bu/tibber-pulse-bot/commit/0f0a6c729d285d1b3e584171e460485470298d73) · [Tagged commit](https://github.com/0Bu/tibber-pulse-bot/commit/b413a09a147c5ad61a0f71c66279b8af100de54e)
