package output

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/url"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
)

// The broker's retained configs are the inventory across process restarts.
// MQTT does not signal the end of replay, so keep the subscription open and
// reconcile late arrivals on subsequent readings and diagnostics.
type retainedEntity struct {
	serial string
	meterIDs
	bridgeURL  string
	name       string
	legacy     bool
	diagnostic bool
}

func (m *MQTTSink) prepareDiscovery(ctx context.Context) error {
	if m.subscribed {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	filter := m.discoveryPrefix + "/+/+/config"
	timeout, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	wake := make(chan struct{}, 1)
	m.replayWake = wake
	token := m.client.Subscribe(filter, 1, func(_ mqtt.Client, msg mqtt.Message) {
		if !msg.Retained() {
			return
		}
		entity, ok := m.retainedOwner(msg.Topic(), msg.Payload())
		if !ok {
			return
		}
		m.replayMu.Lock()
		defer m.replayMu.Unlock()
		if m.retained == nil {
			m.retained = make(map[string]retainedEntity)
		}
		m.retained[msg.Topic()] = entity
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	select {
	case <-timeout.Done():
		return timeout.Err()
	case <-token.Done():
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("mqtt: subscribe %s: %w", filter, err)
	}
	m.replayDenied = false
	if st, ok := token.(*mqtt.SubscribeToken); ok && st.Result()[filter] >= 0x80 {
		m.replayDenied = true
		log.Printf("mqtt: read access denied on %s; remove stale Home Assistant discovery configs manually", filter)
	}
	m.subscribed = true
	return nil
}

func (m *MQTTSink) retainedOwner(topic string, payload []byte) (retainedEntity, bool) {
	var cfg struct {
		StateTopic string `json:"state_topic"`
		UniqueID   string `json:"unique_id"`
		Device     struct {
			Identifiers []string `json:"identifiers"`
			URL         string   `json:"configuration_url"`
		} `json:"device"`
	}
	path, ok := strings.CutPrefix(topic, m.discoveryPrefix+"/")
	parts := strings.Split(path, "/")
	if !ok || len(parts) != 3 || parts[2] != "config" ||
		(parts[0] != "sensor" && parts[0] != "binary_sensor") ||
		(!strings.HasPrefix(parts[1], "tibber_pulse_") && !strings.HasPrefix(parts[1], discovery.BridgePrefix)) {
		return retainedEntity{}, false
	}
	if json.Unmarshal(payload, &cfg) != nil || cfg.UniqueID != parts[1] || len(cfg.Device.Identifiers) == 0 || len(cfg.Device.Identifiers) > 2 || cfg.Device.Identifiers[0] == "" {
		return retainedEntity{}, false
	}
	serial := cfg.Device.Identifiers[0]
	entity := retainedEntity{serial: serial, bridgeURL: cfg.Device.URL}
	if len(cfg.Device.Identifiers) == 2 {
		pair, ok := strings.CutPrefix(cfg.Device.Identifiers[1], meterIDPrefix)
		server, device, split := strings.Cut(pair, ":")
		if !ok || !split || (server == "" && device == "") || strings.Contains(device, ":") || (serial != server && serial != device) {
			return retainedEntity{}, false
		}
		entity.meterIDs = meterIDs{server, device}
	}
	if strings.HasPrefix(serial, discovery.BridgePrefix) {
		name, ok := strings.CutPrefix(cfg.UniqueID, serial+"_")
		if !ok || name == "" || cfg.StateTopic != m.prefix+"/bridge/"+name {
			return retainedEntity{}, false
		}
		return retainedEntity{serial: serial, legacy: true}, true
	}
	diagnostic := cfg.StateTopic == m.prefix+"/diagnostics"
	specs := discovery.Sensors
	if diagnostic {
		specs = discovery.Diagnostics
	} else if cfg.StateTopic != m.prefix+"/readings" {
		return retainedEntity{}, false
	}
	dev := discovery.Device{MeterSerial: serial}
	for name, spec := range specs {
		if discovery.ConfigTopic(m.discoveryPrefix, name, spec, dev) == topic {
			entity.name, entity.diagnostic = name, diagnostic
			return entity, true
		}
	}
	return retainedEntity{}, false
}

func (m *MQTTSink) collectRetained() {
	// The MQTT callback must stay free to receive messages while this
	// goroutine waits for broker acknowledgements.
	m.replayMu.Lock()
	if len(m.retained) > 0 {
		if m.history == nil {
			m.history = make(map[string]retainedEntity)
		}
		maps.Copy(m.history, m.retained)
	}
	if m.pending == nil {
		m.pending = m.retained
	} else {
		maps.Copy(m.pending, m.retained)
	}
	m.retained = nil
	m.replayMu.Unlock()
}

func (m *MQTTSink) setAwaitingAlias(reason string) {
	m.awaitingAlias = true
	if !m.awaitingAliasLogged {
		m.awaitingAliasLogged = true
		log.Printf("mqtt discovery paused: %s", reason)
	}
}

// A SUBACK grants the subscription; retained messages can follow it. Hold
// the first raw-identity update briefly for positive evidence, while keeping
// the subscription after the deadline so slow replay can still reconcile.
func (m *MQTTSink) recoverDiscoveryIdentity(ctx context.Context, state map[string]any) error {
	m.collectRetained()
	var recovered bool
	if !m.replayChecked && m.rawIdentity() {
		m.replayChecked = true
		if !m.replayDenied && m.initialReplayWait > 0 {
			settleWait := m.replaySettleWait
			if settleWait <= 0 {
				settleWait = min(50*time.Millisecond, m.initialReplayWait)
			}
			deadline := time.NewTimer(m.initialReplayWait)
			defer deadline.Stop()
			var settle *time.Timer
			var settleC <-chan time.Time
			defer func() {
				if settle != nil {
					settle.Stop()
				}
			}()
			armSettle := func() {
				if settle == nil {
					settle = time.NewTimer(settleWait)
				} else {
					if !settle.Stop() {
						select {
						case <-settle.C:
						default:
						}
					}
					settle.Reset(settleWait)
				}
				settleC = settle.C
			}
			if len(m.history) > 0 {
				armSettle()
			}
		wait:
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-deadline.C:
					m.collectRetained()
					recovered = m.restoreIdentity()
					break wait
				case <-settleC:
					settleC = nil
					m.collectRetained()
					recovered = m.restoreIdentity()
					if recovered || m.awaitingAlias {
						break wait
					}
				case <-m.replayWake:
					m.collectRetained()
					armSettle()
				}
			}
		} else {
			recovered = m.restoreIdentity()
		}
	} else {
		recovered = m.restoreIdentity()
	}
	if recovered && m.identityUncertain {
		// Late replay may corroborate a raw ID in this telegram.
		m.observeMeter(state)
	}
	return nil
}

// A retained typed key is stronger than an untyped 1.0.52 serial. Multiple
// keys for the same pair are ordered deterministically by server ID. Two
// different pairs matching a single observed alias require another field.
func (m *MQTTSink) restoreIdentity() bool {
	m.awaitingAlias = false
	if !m.rawIdentity() {
		m.awaitingAliasLogged = false
		return false
	}
	blocked := map[string]bool{}
	for _, e := range m.history {
		if e.legacy || e.serial == m.retiredSerial {
			continue
		}
		typed := e.meterIDs != (meterIDs{})
		matches, conflicts := e.compare(m.wireIDs)
		if conflicts {
			blocked[e.serial] = true
			continue
		}
		if typed && !matches {
			// Same literal key in unrelated ID namespaces is insufficient.
			if e.serial == m.device.MeterSerial || e.serial == m.wireIDs.serverID || e.serial == m.wireIDs.deviceID {
				blocked[e.serial] = true
			}
		}
	}
	var best retainedEntity
	bestRank := 0
	var compatible meterIDs
	for _, e := range m.history {
		if e.legacy || e.serial == m.retiredSerial || blocked[e.serial] {
			continue
		}
		typed := e.meterIDs != (meterIDs{})
		matches, _ := e.compare(m.wireIDs)
		if !m.sameBridge(e) && !(m.wireIDs.serverID != "" && m.wireIDs.deviceID != "" && (matches || e.serial == m.wireIDs.serverID || e.serial == m.wireIDs.deviceID)) {
			continue
		}
		if typed && !matches {
			continue
		}
		if !typed && e.serial != m.wireIDs.deviceID && e.serial != m.wireIDs.serverID {
			continue
		}
		if _, clashes := compatible.compare(e.meterIDs); clashes {
			m.setAwaitingAlias("competing retained discovery histories match observed raw meter ID; waiting for another identifier")
			return false
		}
		compatible.serverID = cmp.Or(compatible.serverID, e.serverID)
		compatible.deviceID = cmp.Or(compatible.deviceID, e.deviceID)
		rank := 1
		if e.serverID != "" {
			rank += 2
		}
		if e.deviceID != "" {
			rank += 2
		}
		if e.serial == cmp.Or(m.wireIDs.serverID, e.serverID) {
			rank++
		}
		if rank > bestRank || (rank == bestRank && e.serial < best.serial) {
			best = e
			bestRank = rank
		}
	}
	if bestRank == 0 {
		if blocked[m.device.MeterSerial] {
			key := m.wireIDs.besides(m.device.MeterSerial)
			if key == "" || blocked[key] {
				m.setAwaitingAlias("observed raw meter ID conflicts with another meter's retained discovery config; waiting for another identifier")
				return false
			}
			m.awaitingAliasLogged = false
			m.device.MeterSerial = key
			m.meterIDs = m.wireIDs
			m.updateMeterIDLink()
			return true
		}
		m.awaitingAliasLogged = false
		return false
	}
	m.awaitingAliasLogged = false
	m.device.MeterSerial = best.serial
	m.serverID = cmp.Or(m.wireIDs.serverID, compatible.serverID)
	m.deviceID = cmp.Or(m.wireIDs.deviceID, compatible.deviceID)
	m.updateMeterIDLink()
	return true
}

func (m *MQTTSink) corroboratedHistory(serial string) bool {
	if !m.rawIdentity() || serial == "" || serial == m.retiredSerial {
		return false
	}
	for _, e := range m.history {
		if e.legacy || e.serial != serial {
			continue
		}
		match, conflict := e.compare(m.wireIDs)
		if match && !conflict || (e.meterIDs == (meterIDs{}) && (serial == m.wireIDs.serverID || serial == m.wireIDs.deviceID)) {
			return true
		}
	}
	return false
}

func (m *MQTTSink) sameBridge(e retainedEntity) bool {
	if e.bridgeURL == "" {
		return true
	}
	u, err := url.Parse(e.bridgeURL)
	if err != nil || u.Scheme != "http" {
		return false
	}
	ours, err := url.Parse("http://" + m.device.BridgeHost)
	if err != nil {
		return false
	}
	return strings.EqualFold(ours.Hostname(), u.Hostname()) && cmp.Or(ours.Port(), "80") == cmp.Or(u.Port(), "80")
}

func (m *MQTTSink) clearStaleConfigs(ctx context.Context) error {
	hostID := (discovery.LegacyBridgeDevice{Host: m.device.BridgeHost}).Identifier()
	euiID := (discovery.LegacyBridgeDevice{EUI: m.legacyEUI}).Identifier()
	for topic, entity := range m.pending {
		switch {
		case entity.legacy:
			if entity.serial != hostID && (m.legacyEUI == "" || entity.serial != euiID) {
				if m.legacyEUI != "" {
					delete(m.pending, topic)
				}
				continue
			}
		case m.device.MeterSerial == "":
			continue
		case entity.serial == m.device.MeterSerial:
			// Refresh pre-upgrade configs even if a field is now absent.
			values := map[string]any{entity.name: nil}
			var err error
			if entity.diagnostic {
				err = m.announceValues(ctx, values, discovery.Diagnostics, m.diagnosticsDiscovered, "/diagnostics", m.diagnosticsExpireAfter)
			} else {
				err = m.announceValues(ctx, values, discovery.Sensors, m.readingsDiscovered, "/readings", m.readingsExpireAfter)
			}
			if err != nil {
				return err
			}
			delete(m.pending, topic)
			continue
		case !m.sameBridge(entity):
			delete(m.pending, topic)
			continue
		}
		if !entity.legacy && entity.serial != m.retiredSerial && m.rawIdentity() {
			if m.corroboratedHistory(entity.serial) {
				// This is another corroborated history of the same meter.
				delete(m.pending, topic)
				continue
			}
			if m.serverID == "" || m.deviceID == "" {
				// An untyped 1.0.52 config might be the still-unseen alias.
				// Keep it for reconsideration when the meter sends both fields.
				if entity.meterIDs == (meterIDs{}) {
					continue
				}
			}
		}
		if err := m.publish(ctx, topic, true, ""); err != nil {
			return err
		}
		delete(m.pending, topic)
		delete(m.history, topic)
	}
	return nil
}
