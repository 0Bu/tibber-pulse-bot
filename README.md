# tibber-pulse-bot

Read SML 1.04 meter telegrams from a local **Tibber Pulse Bridge** and republish
them to **MQTT** (or stdout). Lightweight Go binary, single static container,
no Home Assistant required.

- **Live push** via WebSocket (`ws://<bridge>/ws`) — one MQTT message per
  meter telegram (~2–4 s on a typical Landis+Gyr E220)
- **Polling fallback** via HTTP `/node_data.json` (legacy `/data.json`) for
  older bridge firmware — chosen automatically when `/ws` is unavailable
- Decodes manufacturer + serial number from the FNN server-ID
- Auto-reconnect on bridge-side TCP drops
- Distroless container (~9 MB), readable as `kubectl logs` / `docker logs`

> Inspired by [marq24/ha-tibber-pulse-local](https://github.com/marq24/ha-tibber-pulse-local).
> That integration targets Home Assistant; this project is a standalone CLI/container
> for users who want the data on their own MQTT bus and pipe it elsewhere
> (Telegraf → InfluxDB, Node-RED, openHAB, …).

---

## Prerequisites

- A Tibber Pulse Bridge with a SML 1.04 meter (e.g. Landis+Gyr E220)
- The 9-character bridge admin password (printed on the sticker, format `XXXX-XXXX`)
- `webserver_force_enable` (param 39) set to `TRUE` on the bridge — see
  [Enabling the local web server](#enabling-the-local-web-server) below
- An MQTT broker (e.g. Mosquitto)

If your meter is in PIN-locked mode, ask your *Messstellenbetreiber* (MSB) to
unlock the optical interface — see [Meter PIN & data scope](#meter-pin--data-scope).

### Enabling the local web server

Out of the box, the Tibber Pulse Bridge keeps its local HTTP server **off**
to save power and limit attack surface. The bot needs it on. The setting
is `param 39 / webserver_force_enable` and changing it requires putting
the bridge into **AP (access-point) mode** once — the local web UI is
unreachable in normal operation precisely because of this flag.

You only need to do this once per bridge.

**Hardware:** the bridge is the small white plug-in box that sits in your
fuse cabinet next to (or wirelessly near) the meter. It has an LED on
the front and a tiny **reset/pairing button** in a pinhole on the side
(some revisions have a visible button instead).

#### 1. Enter AP mode

1. Unplug the bridge from the wall outlet.
2. With a paperclip / SIM tool, **press and hold the pinhole button**.
3. **Plug the bridge back in** while still holding the button.
4. Keep holding for ~10 s, until the LED starts blinking **blue**.
5. Release. The bridge is now broadcasting a temporary WiFi network.

#### 2. Connect to the bridge's AP

- On your phone or laptop, look for a WiFi SSID like
  **`TibberBridge-XXXXXX`** (the suffix matches the EUI on the sticker).
- The WPA2 password is the **same 9-character code** printed on the
  bridge sticker (format `XXXX-XXXX`) — the one you also use as the
  admin password later.
- After connecting, the bridge's gateway is typically `10.133.70.1`.
  Some firmware revisions advertise a captive portal that pops up
  automatically.

#### 3. Flip param 39

1. Open `http://10.133.70.1/` in a browser.
2. Log in with username `admin`, password = the same 9-char code.
3. Click **Params** in the top nav.
4. Scroll to **`param_id 39  webserver_force_enable`** (it's a `bool`,
   currently `FALSE`).
5. Set it to **`TRUE`** and click **Save** / **Apply**.
6. While you're there, write down the **EUI** shown on the **Nodes** page
   (16-hex-char string) for identifying legacy bridge diagnostics.

#### 4. Leave AP mode

- **Unplug and replug** the bridge (no button this time).
- It boots back into normal mode, reconnects to your home WiFi, and the
  web server now answers on its DHCP IP.

#### 5. Verify

```bash
curl -u admin:XXXX-XXXX -I "http://<bridge-ip>/node_data.json?node_id=1"
# (or /data.json?node_id=1 on older firmware)
# expect: HTTP/1.1 200 OK   Content-Type: text/text
```

If you get `401 Unauthorized` instead, the password is wrong. If you get
no response at all, the bridge isn't reachable on your LAN — check DHCP /
that it actually rejoined WiFi. If you get the SPA HTML shell from
`http://<bridge-ip>/`, the web server is up but you may have hit the SPA
route (`/nodes/1/data`) instead of the data endpoint
(`/node_data.json?node_id=1` or `/data.json?node_id=1`); use the JSON path.

> **Note**: AP mode also doubles as a factory-reset entry point. Holding
> the button longer (~30 s) on some firmware revisions wipes the WiFi
> credentials. If you only want to flip param 39, release as soon as the
> LED turns blue.

---

## Run with Docker

Run the published image, pinned by digest (kept current by Renovate):

```bash
docker run --rm \
  -e TIBBER_PULSE_PASSWORD=XXXX-XXXX \
  ghcr.io/0bu/tibber-pulse-bot:1.0.57@sha256:0ffee8fc3f32219ef03cef8c103e4ee8eebf46e423ceaf11c1665dcbd21e0999 \
  --pulse-host 192.168.107.118 \
  --mqtt-host 192.168.1.27
```

For historical verification of version 1.0.48, the published image records
commit `0f0a6c729d28` and the Git tag resolves to `b413a09a147c`.
Both commits contain the same Git tree, `c3925c98fd8f`. [Image source commit](https://github.com/0Bu/tibber-pulse-bot/commit/0f0a6c729d285d1b3e584171e460485470298d73) · [Tagged commit](https://github.com/0Bu/tibber-pulse-bot/commit/b413a09a147c5ad61a0f71c66279b8af100de54e)

To build and run a local image from source:

```bash
docker build -t tibber-pulse-bot .

docker run --rm \
  -e TIBBER_PULSE_PASSWORD=XXXX-XXXX \
  tibber-pulse-bot \
  --pulse-host 192.168.107.118 \
  --mqtt-host 192.168.1.27
```

## Run with docker-compose

Compose runs the **published image** from GHCR, pinned by digest and kept
current by Renovate. To build from source instead, use the
[Run with Docker](#run-with-docker) section above.

```bash
cp .env.example .env
$EDITOR .env                 # fill in TIBBER_PULSE_*, MQTT_*
docker compose up -d
docker compose logs -f
```

`.env` is git-ignored. Compose uses the values from it for both the bridge
password (env var) and CLI flags (substituted into `command:`).

Compose assigns container names per project and uses the project name as the
MQTT client ID. The default topic prefix is `tibber/pulse`. For multiple
meters on a shared broker, give each meter a **distinct `MQTT_TOPIC`** so its
readings, diagnostics, and retained availability have separate topics.

For example, set the bridge connection and `MQTT_TOPIC=meters/house` in
`.env.house`, and the other bridge and `MQTT_TOPIC=meters/garage` in
`.env.garage`. Start each as its own project.

```bash
docker compose -p house --env-file .env.house up -d
docker compose -p garage --env-file .env.garage up -d
```

MQTT client IDs must be unique across all hosts using the broker. If two hosts
use the same project name, set a distinct `MQTT_CLIENT_ID` in each env file.
For compatibility with brokers that accept only the required MQTT 3.1.1 ID
format, choose 1–23 ASCII letters or digits for the project name or client ID
(for example, `meterGarage1` for `MQTT_CLIENT_ID`).

## Run as a binary

```bash
go build -o tibber-pulse-bot ./cmd/tibber-pulse-bot

# Live push to MQTT (default)
./tibber-pulse-bot \
  --pulse-host 192.168.107.118 \
  --pulse-password XXXX-XXXX \
  --mqtt-host 192.168.1.27

# Stdout only — no --mqtt-host
./tibber-pulse-bot \
  --pulse-host 192.168.107.118 \
  --pulse-password XXXX-XXXX

# Polling fallback for old bridge firmware
./tibber-pulse-bot --mode poll --interval 10s \
  --pulse-host 192.168.107.118 \
  --pulse-password XXXX-XXXX \
  --mqtt-host 192.168.1.27
```

## Run on Kubernetes

A self-contained Helm chart lives in [`chart/`](chart/) — see
[`chart/README.md`](chart/README.md) for full configuration options.

```bash
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 \
  --set pulse.existingSecret=tibber-pulse \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

---

## Modes

| Mode | When to use | Cadence |
|---|---|---|
| `push` (default) | Bridge firmware ≥ `1428-6debbaf6` / `795-379a5e21`. Lower latency, no polling load. | one frame per meter telegram (~2–4 s) |
| `poll` | Older firmware that returns 404 on `/ws` | every `--interval` |

Push automatically reconnects when the bridge drops the TCP socket (every
30–60 s typical) — those events are silent unless you pass `-v`.

An HTTP 404 on `/ws` selects polling immediately. If push delivers no usable
meter telegram, the bot probes the HTTP data endpoint. At startup it waits up
to 15 seconds (less with a shorter idle timeout). After the first usable
telegram it waits for the configured idle timeout. Status traffic and repeated
disconnects cannot postpone the probe. A timed fallback requires a decodable
meter reading from HTTP. In both polling and timed probes, the bot caches a
data endpoint only after decoding meter readings. If an HTTP 200 response
ends before the full body arrives, exceeds the size limit, or contains no
decodable readings, the bot tries the other endpoint. Set the idle timeout
to zero to disable timed probes.

## CLI flags

| Flag | Default | Description |
|---|---|---|
| `--pulse-host` | (required) | Bridge IP / hostname for local HTTP and WebSocket access. Explicit TLS URLs are rejected. |
| `--pulse-password` | `$TIBBER_PULSE_PASSWORD` | Bridge admin password |
| `--pulse-node` | `1` | Bridge node id (node metrics & poll mode) |
| `--mode` | `push` | `push` (WebSocket) or `poll` (HTTP) |
| `--interval` | `10s` | Poll interval (poll mode, and push mode after its automatic fallback to poll; must be positive in poll mode, push falls back with `10s` if it is not) |
| `--ws-idle-timeout` | `60s` | Probe polling when no usable meter telegram arrives; zero disables timed probes |
| `--reconnect-delay` | `100ms` | Delay before reconnecting after WS drop (100ms avoids dropped telegrams) |
| `--mqtt-host` | (empty → stdout) | MQTT broker host |
| `--mqtt-port` | `1883` | MQTT broker port |
| `--mqtt-topic` | `tibber/pulse` | Topic prefix |
| `--mqtt-client-id` | `tibber-pulse-bot` | MQTT client id |
| `--quiet` | `false` | Suppress per-update stdout when `--mqtt-host` is set |
| `-v` | `false` | Log every WS reconnect (default: only real errors) |
| `--ha-discovery` | `false` | Publish Home Assistant MQTT-Discovery configs |
| `--ha-discovery-prefix` | `homeassistant` | HA discovery topic prefix |
| `--metrics-interval` | `60s` | Bridge diagnostics poll cadence; `0` disables |
| `--expire-after` | `0` (auto) | HA `expire_after` in seconds for readings: `0` = auto (30 s push, `max(30, 3×--interval)` poll, and after a push→poll fallback), `>0` = that value, `<0` = disabled (readings and diagnostics). Diagnostics get `max(3×--metrics-interval, readings value)` |
| `--version` | `false` | Print version and exit |

## MQTT topics

The bot publishes all live state on two non-retained MQTT topics plus one
retained availability topic:

- `<topic-prefix>/readings` — one JSON object per SML telegram
- `<topic-prefix>/diagnostics` — one JSON object per `--metrics-interval` when at least one diagnostic value is available
- `<topic-prefix>/status` — retained `online` / `offline`; `online` on every
  (re)connect, `offline` on clean shutdown and as MQTT Last Will on a crash

Example readings payload:

```json
{
  "power_total": 3,
  "energy_import_total": 2423174.8,
  "energy_export_total": 253615.6,
  "manufacturer": "LGZ",
  "meter_serial": "LGZ-81199038"
}
```

Known OBIS values use these JSON field names:

- `power_total`, `power_l1` / `l2` / `l3` — current active power [W]
- `energy_import_total`, `energy_export_total` — total energy [Wh]
- `energy_import_t1` / `t2`, `energy_export_t1` / `t2` — per-tariff energy [Wh]
- `voltage_l1` / `l2` / `l3`, `current_l1` / `l2` / `l3`, `frequency`
- `manufacturer` — 3-letter ASCII (e.g. `LGZ`)
- `meter_serial` — the FNN serial (e.g. `LGZ-81199038`), or the source-specific identity described under Home Assistant discovery when only raw IDs are available
- `server_id` — raw server identifier as hex (OBIS 1-0:96.1.0*255 or the SML response header)
- `device_id` — equipment identifier (OBIS 1-0:0.0.9*255)

The server ID in the OBIS list takes precedence. When the list has neither a
server ID nor an equipment ID, the bot uses the server ID from the response
header and decodes its FNN serial if present. When the list has only an
equipment ID, the bot publishes it as `device_id` and also publishes the header
as `server_id` if the two match byte for byte.

Each complete telegram with readings produces its own MQTT document, including
when several arrive in one poll. Boolean OBIS values keep their JSON boolean
type. An empty SML octet string is published as the JSON string `""`. Numeric
zero is published as `0`. The bot omits structured values such as `SML_Time`
and publishes the other readings in the same list.

Unknown OBIS codes remain available in the readings payload's nested `obis`
object instead of creating arbitrary topics:

```json
{"obis":{"1-0:96.50.1*1":7}}
```

Bridge health is fetched from `/node_metrics.json` (or legacy `/metrics.json`),
`/nodes.json`, and `/status.json` every `--metrics-interval` (default 60s). The diagnostics JSON
is deliberately limited to the values needed to recognize a bridge, meter
link, or WiFi problem:

| JSON field | Meaning |
|---|---|
| `bridge_available` | Pulse node reachable |
| `last_data_age` | Seconds since the last meter telegram |
| `meter_link_rssi` | Meter-to-bridge radio signal [dBm] |
| `wifi_rssi` | Bridge-to-router signal [dBm] |
| `bridge_battery_voltage` | Pulse node supply voltage [V] |
| `bridge_temperature` | Pulse node temperature [°C] |
| `corrupt_readings` | Corrupt telegram counter |

If one endpoint fails, the bot publishes the fields available from the
others. It checks the node ID before using measurements and tries the other
metrics endpoint if the preferred response is unusable or contains an
invalid value. If that fallback also fails, valid measurements from a
matching node can still be published. In `/nodes.json` it reads availability
and data age independently for the configured node. Older firmware may omit
the node ID in a single-node object. A missing or malformed diagnostic
value appears as unknown. Zero and false are valid measurements. The
corrupt-reading counter requires a cumulative firmware counter.

No per-value state topics are emitted. Home Assistant discovery still uses one
retained config topic per entity, as required by HA, but every measurement
reads from the shared `readings` JSON and every diagnostic reads from the
shared `diagnostics` JSON.

## Home Assistant integration

Pass `--ha-discovery` to enable [MQTT
Discovery](https://www.home-assistant.io/integrations/mqtt/#mqtt-discovery).
On the first SML frame the bot publishes one **retained** config message per
known entity. HA groups meter readings and bridge diagnostics under one Device
named after the meter serial (e.g. `Tibber Pulse LGZ-81199038`). Diagnostics
appear in that device's **Diagnostics** section through
`entity_category: diagnostic`; there is no separate bridge device.

Every entity references `<topic-prefix>/status` as its availability topic, so
HA marks the whole device unavailable when the bot stops or loses the broker.
Entities also carry `expire_after` (see `--expire-after`), so values go
unavailable instead of freezing when the bot is still connected but the meter
or bridge stops delivering.

```bash
tibber-pulse-bot --pulse-host 192.168.107.118 --pulse-password ... \
  --mqtt-host 192.168.1.27 --ha-discovery
```

Each entity gets the right `device_class` / `state_class` /
`unit_of_measurement` so it shows up correctly in the HA Energy dashboard
(`energy_import_total` and `energy_export_total` are tagged as
`total_increasing` energy in Wh — usable as Grid consumption / Return to
grid sources directly). When the MSB later enables the extended EDL40
profile (per-phase power, voltage, current, frequency), those entities
appear in HA automatically — the bot announces newly seen sensors on the fly.

With discovery enabled, HA checks the `meter_serial` field on readings and
diagnostics before accepting a value. An FNN meter keeps its existing serial
and entity IDs. For other meters the bot derives the field from the exact
`--mqtt-topic` and the observed server and device IDs. Two bridges sharing a
broker need distinct topic prefixes. Keep each prefix stable across restarts.
Automations that need the meter's original identifiers can read `server_id`
and `device_id` directly.

A server ID and a device ID seen in separate telegrams may belong to different
meters. While the evidence is ambiguous, readings and diagnostics continue on
MQTT and the affected HA entities show unknown. A meter that only reports one
kind of raw ID can get its own entity. Confirmation of a full pair can create
a new entity for that pair. If an older retained pair could also match the
only raw ID a meter sends, HA waits for a distinguishing observation. To move
that installation to a new single-ID entity, back up the old configs and
remove the obsolete ones after verifying which meter is connected. When a
physical replacement reports only the same identifier as its predecessor,
the stream can distinguish the two only once a different identifier arrives.

**Upgrading an existing raw-ID installation.** Grant the bot `SUBSCRIBE` on
`<ha-discovery-prefix>/+/+/config` and permission to update or remove its own
retained configs. To preserve an existing HA unique ID, the bot looks for a
retained total-power config for the same MQTT prefix and a complete server
and device ID pair matching the meter. It checks each sensor's config before
reusing that sensor's unique ID. Missing, partial, or conflicting ownership
evidence can therefore result in a new entity. Check HA dashboards and Energy
settings if they reference one of those entities. Raw meters also get a new
HA device identifier. Review automations tied to the device even when the
individual entity IDs are preserved.

The bot processes late discovery messages and deletions and reads the broker's
retained configs again after reconnecting. During a meter replacement it can
remove an old sensor that arrives after its verified total-power config was
deleted. That proof lasts for the current MQTT session and replacement meter.
If the bot restarts or reconnects between those messages, the old sensor can
remain as unknown. Check its state topic before removing it manually.

A global config with unverified ownership can also remain alongside its
replacement. If old installations overwrote each other's configs, the broker
can only supply the last retained payload per topic. Restoring an overwritten
config requires a backup. When upgrading from a version with unguarded
templates and replacing a meter at the same time, remove the retired meter's
old configs first.

## Stdout output

- **No `--mqtt-host`**: full multi-line block per update (debug / interactive).
- **With `--mqtt-host`**: one compact line per update, container-log friendly:
  ```
  19:46:08 P=0.000W   Eimp=2423174.800Wh Eexp=253615.600Wh
  19:46:11 P=4.000W   Eimp=2423174.800Wh Eexp=253615.600Wh
  ```
  No in-place overwriting — that doesn't work in `docker logs` /
  `kubectl logs` and would bloat the log with ANSI escapes. Use `--quiet` to
  suppress entirely.

---

## Meter PIN & data scope

The PIN you enter at the meter's LCD typically only enables the **momentary
power output** on the optical interface (otherwise the bridge reads nothing
from a fresh meter). It does **not** automatically widen the data set.

A "minimal" InfoDF profile sends only:

- `1-0:1.8.0` — total import [Wh]
- `1-0:2.8.0` — total export [Wh]
- `1-0:16.7.0` — sum power [W]
- `1-0:96.1.0` — server-ID

To get per-phase power/voltage/current and frequency you have to ask your
*Messstellenbetreiber* (MSB) to switch the meter to the **extended InfoDF /
EDL40 profile**. The bot will pick the new fields up automatically — no code
or config change needed; they just start appearing in MQTT.

---

## Project layout

```
.
├── cmd/tibber-pulse-bot/   # CLI entrypoint
├── cmd/sml-inspect/        # SML 1.04 inspection and decoding CLI
├── internal/discovery/     # Home Assistant MQTT discovery specifications
├── internal/pulse/         # Bridge HTTP + WebSocket clients
├── internal/sml/           # SML 1.04 parsing + OBIS mapping
├── internal/output/        # Stdout / MQTT / Tee sinks
├── chart/                  # Helm chart
├── Dockerfile              # multistage, distroless static
└── docker-compose.yml
```

## License

[MIT](LICENSE)
