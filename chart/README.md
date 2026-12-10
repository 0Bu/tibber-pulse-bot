# tibber-pulse-bot Helm chart

Deploys [`tibber-pulse-bot`](https://github.com/0Bu/tibber-pulse-bot) into a
Kubernetes cluster: a single Deployment that connects to a local Tibber Pulse
Bridge over WebSocket and republishes meter readings to MQTT.

## Prerequisites

- Kubernetes ≥ 1.24, Helm ≥ 3.10
- Network reachability from the cluster to the Pulse Bridge (LAN-local)
- An MQTT broker reachable from the cluster (e.g. Mosquitto in the same cluster)
- The 9-character bridge admin password (printed on the bridge sticker)
- `webserver_force_enable` must be `TRUE` on the bridge — set it once via the
  bridge's AP-mode console

## Install

The two pieces of secret/host info — bridge IP and bridge password — must be
supplied at install time. There is no committed default for either.

There are three mutually exclusive ways to supply the bridge password —
the chart fails the install if none or more than one is set.

### Inline password (quick / dev)

```bash
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 \
  --set pulse.password=XXXX-XXXX \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

The chart renders a `Secret` with the password and mounts it into the
container as `TIBBER_PULSE_PASSWORD`.

### Sealed-Secret ciphertext in `values.yaml` (recommended for GitOps)

Mirrors the [`telegraf` chart in
rpi-k3s-cluster](https://github.com/0Bu/rpi-k3s-cluster/tree/main/telegraf):
the encrypted password is checked into git, the in-cluster
[bitnami/sealed-secrets](https://github.com/bitnami-labs/sealed-secrets)
controller decrypts it into a normal `Secret` at apply-time.

With the default strict scope, `kubeseal --raw` binds the ciphertext to the
SealedSecret's final `metadata.name` and the namespace where it will be
installed. The chart takes `fullnameOverride` if set, otherwise the Helm
release name. It truncates that value to 63 characters and removes all
trailing hyphens and dots. The generated Secret and the Deployment's `secretKeyRef`
use the same name.

This Bash example installs the release in `default`. To name its Secret
`meter-east`, set `FULLNAME_OVERRIDE=meter-east` before computing
`SECRET_NAME`. Supply the bridge password in `TIBBER_PULSE_PASSWORD`.

```bash
RELEASE=tibber-pulse-bot
NAMESPACE=default
FULLNAME_OVERRIDE=''  # Use the release name by default.
SECRET_NAME=$(printf '%.63s' "${FULLNAME_OVERRIDE:-$RELEASE}" | sed -E 's/[-.]+$//')

CIPHER=$(printf '%s' "${TIBBER_PULSE_PASSWORD:?set the bridge password}" | kubeseal --raw \
  --scope strict --name "$SECRET_NAME" --namespace "$NAMESPACE" \
  --controller-namespace kube-system)

helm install "$RELEASE" ./chart \
  --namespace "$NAMESPACE" \
  --set-string fullnameOverride="$FULLNAME_OVERRIDE" \
  --set pulse.host=192.168.107.118 \
  --set-string pulse.sealedSecret.encryptedPassword="$CIPHER" \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

For GitOps, store the ciphertext in `pulse.sealedSecret.encryptedPassword`
and use the same release settings and destination namespace when syncing.
Re-seal a strict ciphertext whenever the effective name or destination
namespace changes. `--controller-namespace` identifies where the controller
runs and can differ from the Secret's namespace.

If you encrypted with `kubeseal --scope namespace-wide` or `cluster-wide`,
also set `pulse.sealedSecret.scope` to match.

### Pre-existing Secret (recommended for prod / GitOps)

Create the secret out-of-band (sealed-secrets, external-secrets, sops-flux,
manual `kubectl`, …) with one key:

```bash
kubectl create secret generic tibber-pulse \
  --from-literal=TIBBER_PULSE_PASSWORD=XXXX-XXXX
```

Then point the chart at it and leave `pulse.password` empty — setting both fails the install:

```bash
helm install tibber-pulse-bot ./chart \
  --set pulse.host=192.168.107.118 \
  --set pulse.existingSecret=tibber-pulse \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

## Password rotation

The process reads `TIBBER_PULSE_PASSWORD` at startup. The generated Secret keeps
that key across upgrades. The chart also stores a non-secret, versioned marker in
each chart-managed Secret. The replacement Pod waits for that key before it
starts, including while the Sealed Secrets controller is decrypting a change.

- With a SealedSecret, changing the ciphertext triggers a rollout automatically.
  The Secret name and namespace used for sealing stay the same.
- With an inline password, a Helm install or upgrade uses the Helm release
  revision. Each upgrade restarts the Pod. Renderers such as Argo CD use a
  fixed Helm revision. In that case, change `pulse.passwordRevision` to a new
  non-secret value in the same commit as each inline rotation.
- With `pulse.existingSecret`, update the external Secret first. Then change
  `pulse.passwordRevision` or run `kubectl rollout restart deployment/<name>`.
  Pointing the release at a newly named Secret also triggers a rollout.

## Multiple meters

Install one release per bridge and set a distinct `mqtt.topic` for each meter
sharing the broker. The default MQTT client ID derives from the release name
and Kubernetes namespace. Set `mqtt.clientID` explicitly when installations
in different clusters share both names or the broker ACL requires a specific
ID. To keep the earlier chart's ID during upgrade, set it to
`tibber-pulse-bot` for that installation. Use `replicaCount: 0` to pause a
release and `replicaCount: 1` to resume it.

## Configuration

Top-level keys in `values.yaml`:

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/0bu/tibber-pulse-bot` | Container image |
| `image.tag` | pinned `<appVersion>@sha256:<digest>` | Image tag; cleared, it falls back to chart `appVersion` |
| `image.pullPolicy` | `IfNotPresent` | Kubernetes image pull policy |
| `pulse.host` | `""` (required) | Bridge IP / hostname |
| `pulse.node` | `1` | Bridge node id |
| `pulse.password` | `""` | Inline password (dev only) |
| `pulse.passwordRevision` | `""` | Non-secret rotation counter for an inline GitOps password or existing Secret |
| `pulse.sealedSecret.encryptedPassword` | `""` | `kubeseal --raw` ciphertext — chart renders a `SealedSecret` |
| `pulse.sealedSecret.scope` | `""` | Override SealedSecret scope (`namespace-wide`, `cluster-wide`) |
| `pulse.existingSecret` | `""` | Name of existing Secret with key `TIBBER_PULSE_PASSWORD` |
| `mqtt.host` | `""` (required) | MQTT broker host |
| `mqtt.port` | `1883` | MQTT broker port |
| `mqtt.topic` | `tibber/pulse` | Topic prefix |
| `mqtt.clientID` | release- and namespace-specific | MQTT client ID override |
| `mode` | `push` | `push` (WebSocket) or `poll` (HTTP) |
| `pollInterval` | `10s` | Poll cadence (poll mode, and push mode after its automatic fallback to poll) |
| `wsIdleTimeout` | `60s` | Probe HTTP polling if no usable SML reading arrives on WebSocket. The first probe waits at most 15s. Set to 0 to disable timed probes. |
| `reconnectDelay` | `100ms` | Delay before reconnecting after WS drop |
| `quiet` | `false` | Suppress per-update stdout one-liner |
| `verbose` | `false` | Verbose logging: log every WS reconnect |
| `homeAssistant.discovery` | `false` | Publish HA MQTT-Discovery configs |
| `homeAssistant.discoveryPrefix` | `homeassistant` | HA discovery topic prefix |
| `homeAssistant.expireAfter` | `0` | HA `expire_after` seconds for readings: `0` = auto (30 s push, `max(30, 3×pollInterval)` poll and after a push→poll fallback), `>0` = that value, `<0` = disabled; diagnostics get `max(3×metricsInterval, readings value)` |
| `metricsInterval` | `60s` | Reduced bridge diagnostics JSON cadence; `0` disables |
| `replicaCount` | `1` | Set to `0` to pause or `1` to run |
| `resources` | 10m / 16Mi req, 64Mi limit | Container resource requests/limits |
| `podAnnotations` | `{}` | Additional pod annotations |
| `podSecurityContext` | non-root UID/GID 65532 | Pod-level security context |
| `securityContext` | read-only, no privilege escalation | Container security context |
| `nodeSelector` | `{}` | Pod node selector |
| `tolerations` | `[]` | Pod tolerations |
| `affinity` | `{}` | Pod affinity rules |
| `fullnameOverride` | `""` | Override the release name for chart-managed resources, including the Secret name used for strict sealing |

The chart fails the install if `pulse.host` or `mqtt.host` is empty, so
typos surface during `helm install`/`helm upgrade` rather than at runtime.

## Verify

```bash
kubectl logs -l app.kubernetes.io/name=tibber-pulse-bot -f
```

Expected output (push mode, MQTT enabled):

```
mode=push, host=192.168.107.118, output=mqtt://mosquitto:1883/tibber/pulse + compact stdout
19:46:08 P=0.000W   Eimp=2423174.800Wh Eexp=253615.600Wh
19:46:11 P=4.000W   Eimp=2423174.800Wh Eexp=253615.600Wh
```

Subscribe to verify MQTT topics from inside the cluster:

```bash
kubectl run -it --rm mqtt-sub --image=eclipse-mosquitto --restart=Never -- \
  mosquitto_sub -h mosquitto -t 'tibber/pulse/#' -v
```

The subscription shows two state topics, `tibber/pulse/readings` with
one JSON object per SML telegram and `tibber/pulse/diagnostics` with the
reduced bridge-health JSON, plus the retained availability topic
`tibber/pulse/status` (`online`/`offline`). With Home Assistant discovery enabled, both the
measurement and diagnostic entities belong to the same meter device; the
diagnostics appear in its Diagnostics section.

## ArgoCD / GitOps

Mirrors the layout used in the
[rpi-k3s-cluster](https://github.com/0Bu/rpi-k3s-cluster) parent-charts:
this chart is self-contained (no upstream subchart) and can be referenced
from an ArgoCD `Application` with `path: chart` of this repo. Use
`pulse.existingSecret` together with sealed-secrets so no plaintext password
ever lands in git.

## Uninstall

```bash
helm uninstall tibber-pulse-bot
```

Removes the Deployment and the chart-managed Secret (if `pulse.password` was
used). Externally-managed secrets are left untouched.
