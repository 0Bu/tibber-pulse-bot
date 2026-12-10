# Bridge Setup

## Enable Local Web Server (`param 39`)

The Tibber Pulse Bridge disables its local HTTP/WS server by default. Enable `param_id 39` (`webserver_force_enable`) once via AP mode:

1. Unplug the bridge, press and hold the pinhole reset/pairing button, plug it back in, and release after ~10 s when the LED blinks **blue** (holding ~30 s triggers factory reset and wipes WiFi).
2. Connect to the temporary WiFi `TibberBridge-<EUI>` using the 9-character sticker password (`XXXX-XXXX`).
3. Open `http://10.133.70.1/` (username `admin`, password `<sticker-password>`), open **Params**, set `param_id 39` (`webserver_force_enable`) to `TRUE`, and save.
4. Unplug and replug the bridge (no button) to rejoin normal WiFi.

Verify on LAN:

```bash
curl -u admin:XXXX-XXXX -I "http://<bridge-ip>/node_data.json?node_id=1"
# legacy firmware: /data.json?node_id=1 (expect HTTP 200; /nodes/1/data is the HTML SPA route)
```

## Meter PIN & Data Scope

- Entering the meter PIN at the LCD unlocks momentary power on the optical interface (minimal InfoDF: `1-0:1.8.0`, `1-0:2.8.0`, `1-0:16.7.0`, `1-0:96.1.0`).
- Per-phase power, voltage, current, and frequency require the extended InfoDF / EDL40 profile enabled by the *Messstellenbetreiber* (MSB). New fields appear automatically in MQTT and Home Assistant discovery without config changes.
