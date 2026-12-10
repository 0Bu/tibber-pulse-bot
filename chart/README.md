# tibber-pulse-bot Helm Chart

Deploys `tibber-pulse-bot` as a single Kubernetes Deployment (Kubernetes ≥ 1.24, Helm ≥ 3.10, LAN reachability to a bridge with `webserver_force_enable=TRUE`, reachable MQTT broker).

## Install

`pulse.host`, `mqtt.host`, and **exactly one** password mechanism are required (the chart fails closed otherwise):

```bash
# 1. Inline password (dev only)
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 --set pulse.password=XXXX-XXXX \
  --set mqtt.host=mosquitto.default.svc.cluster.local

# 2. SealedSecret (requires the Sealed Secrets controller)
RELEASE=tibber-pulse-bot
NAMESPACE=default
CIPHER=$(printf '%s' "${TIBBER_PULSE_PASSWORD:?set the bridge password}" | kubeseal --raw \
  --scope strict --name "$RELEASE" --namespace "$NAMESPACE")
helm install "$RELEASE" ./chart --namespace "$NAMESPACE" \
  --set pulse.host=192.168.107.118 --set-string pulse.sealedSecret.encryptedPassword="$CIPHER" \
  --set mqtt.host=mosquitto.default.svc.cluster.local

# 3. Existing Secret (must contain key TIBBER_PULSE_PASSWORD)
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 --set pulse.existingSecret=tibber-pulse \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

Strict sealing binds the ciphertext to the destination namespace and Secret name. The chart uses `fullnameOverride` or the release name, truncates it to 63 characters, then removes trailing hyphens and dots. For `namespace-wide` or `cluster-wide` sealing, set `pulse.sealedSecret.scope` to match.

## Operations

- **Password rotation:** `TIBBER_PULSE_PASSWORD` is read at startup. Changing `pulse.sealedSecret.encryptedPassword` rolls out automatically; inline GitOps or `pulse.existingSecret` updates require bumping `pulse.passwordRevision` (or `kubectl rollout restart`).
- **Multiple meters:** Install one release per bridge with distinct `mqtt.topic`. Default `mqtt.clientID` derives from release namespace and name; override via `mqtt.clientID` if needed. Set `replicaCount: 0` to pause.

## Values

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/0bu/tibber-pulse-bot` | Container image |
| `image.tag` | pinned `<appVersion>@sha256:<digest>` | Image tag (falls back to `appVersion` if empty) |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy |
| `pulse.host` | `""` (required) | Bridge IP/hostname |
| `pulse.node` | `1` | Bridge node ID |
| `pulse.password` | `""` | Inline password (dev only) |
| `pulse.passwordRevision` | `""` | Non-secret rotation marker for inline GitOps or existing Secret |
| `pulse.sealedSecret.encryptedPassword` | `""` | `kubeseal --raw` ciphertext |
| `pulse.sealedSecret.scope` | `""` | SealedSecret scope override (`namespace-wide`, `cluster-wide`) |
| `pulse.existingSecret` | `""` | Existing Secret name with key `TIBBER_PULSE_PASSWORD` |
| `mqtt.host` | `""` (required) | MQTT broker host |
| `mqtt.port` | `1883` | MQTT broker port |
| `mqtt.topic` | `tibber/pulse` | MQTT topic prefix |
| `mqtt.clientID` | release/namespace-derived | MQTT client ID override |
| `mode` | `push` | `push` (WebSocket) or `poll` (HTTP) |
| `pollInterval` | `10s` | Poll cadence (poll mode and push→poll fallback) |
| `wsIdleTimeout` | `60s` | Time without usable WebSocket readings before probing HTTP (first probe after at most 15s, `0` disables timed probes) |
| `reconnectDelay` | `100ms` | Delay before WS reconnect |
| `quiet` | `false` | Suppress per-update stdout line |
| `verbose` | `false` | Log every WS reconnect |
| `homeAssistant.discovery` | `false` | Publish HA MQTT Discovery configs |
| `homeAssistant.discoveryPrefix` | `homeassistant` | HA discovery topic prefix |
| `homeAssistant.expireAfter` | `0` | HA `expire_after` seconds (`0`: auto, `>0`: seconds, `<0`: disabled) |
| `metricsInterval` | `60s` | Bridge diagnostics poll interval (`0` disables) |
| `replicaCount` | `1` | Pod count (`0` pauses) |
| `resources` | 10m / 16Mi req, 64Mi limit | Container resource requests/limits |
| `podAnnotations` | `{}` | Pod annotations |
| `podSecurityContext` | non-root UID/GID 65532 | Pod security context |
| `securityContext` | read-only, no priv esc | Container security context |
| `nodeSelector` | `{}` | Node selector |
| `tolerations` | `[]` | Pod tolerations |
| `affinity` | `{}` | Pod affinity rules |
| `fullnameOverride` | `""` | Release resource/Secret name override |
