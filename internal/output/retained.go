package output

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
)

// 1.0.53 and 1.0.54 recorded typed raw IDs as a second HA device identifier.
const meterIDPrefix = "tibber-pulse-ids:"

// The broker's retained configs are the inventory across process restarts.
// MQTT does not signal the end of replay, so keep the subscription open and
// reconcile late arrivals on subsequent readings and diagnostics.
type retainedEntity struct {
	serial     string
	registryID string
	globalRaw  bool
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
	m.replayMu.Lock()
	m.replayGeneration++
	generation := m.replayGeneration
	m.retained = nil
	m.replayMu.Unlock()
	observed := make(map[string]bool)
	token := m.client.Subscribe(filter, 1, func(_ mqtt.Client, msg mqtt.Message) {
		m.replayMu.Lock()
		defer m.replayMu.Unlock()
		topic := msg.Topic()
		if generation != m.replayGeneration || (!msg.Retained() && !observed[topic]) {
			return
		}
		entity, ok := m.retainedOwner(topic, msg.Payload())
		if !ok && !observed[topic] {
			return
		}
		// Brokers deliver a live retained update (including removal) with
		// RETAIN clear. Track further changes at an observed topic even if
		// the operator temporarily removed or replaced its config.
		observed[topic] = true
		if m.retained == nil {
			m.retained = make(map[string]retainedEntity)
		}
		m.retained[topic] = entity
	})
	select {
	case <-timeout.Done():
		return timeout.Err()
	case <-token.Done():
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("mqtt: subscribe %s: %w", filter, err)
	}
	// A new clean session replays the broker's current snapshot. Topics
	// removed while disconnected will never send a tombstone on reconnect.
	m.history, m.pending = nil, nil
	m.replayChecked = false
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
			Serial      string   `json:"serial_number"`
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
	if strings.HasPrefix(serial, "raw_") {
		server, device, ok := discovery.ParseRawIdentifier(serial, m.prefix)
		number := cfg.Device.Serial
		token := discovery.RawToken(number)
		if !ok || len(cfg.Device.Identifiers) != 1 || number == "" || (token != server && token != device && number != server && number != device) {
			return retainedEntity{}, false
		}
		entity.registryID = serial
		serial = cfg.Device.Serial
		entity.serial = serial
		entity.meterIDs = meterIDs{server, device}
	} else if len(cfg.Device.Identifiers) == 2 {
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
	dev := discovery.Device{MeterSerial: serial, RegistryID: entity.registryID}
	for name, spec := range specs {
		if discovery.ConfigTopic(m.discoveryPrefix, name, spec, dev) == topic {
			entity.name, entity.diagnostic = name, diagnostic
			entity.globalRaw = entity.registryID == "" && (entity.meterIDs != (meterIDs{}) || strings.Trim(serial, "0123456789abcdefABCDEF") == "")
			return entity, true
		}
		if entity.registryID != "" {
			// A migrated entity retains its old unique ID and now uses the
			// source-qualified device identifier and state guard.
			legacy := discovery.Device{MeterSerial: serial}
			if discovery.ConfigTopic(m.discoveryPrefix, name, spec, legacy) == topic {
				entity.name, entity.diagnostic, entity.globalRaw = name, diagnostic, true
				return entity, true
			}
		}
	}
	return retainedEntity{}, false
}

func (m *MQTTSink) collectRetained() {
	// The MQTT callback must stay free to receive messages while this
	// goroutine waits for broker acknowledgements.
	m.replayMu.Lock()
	for topic, entity := range m.retained {
		if entity.serial == "" {
			delete(m.history, topic)
			delete(m.pending, topic)
			continue
		}
		if m.history == nil {
			m.history = make(map[string]retainedEntity)
			m.pending = make(map[string]retainedEntity)
		}
		m.history[topic], m.pending[topic] = entity, entity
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

// Waiting briefly avoids a provisional discovery entity on ordinary upgrades.
// Attribution and migration still require positive evidence after this window.
func (m *MQTTSink) recoverDiscoveryIdentity(ctx context.Context) error {
	if !m.replayChecked && m.rawIdentity() {
		if !m.replayDenied && m.initialReplayWait > 0 {
			deadline := time.NewTimer(m.initialReplayWait)
			defer deadline.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-deadline.C:
			}
		}
		m.replayChecked = true
	}
	m.collectRetained()
	m.resolveRawIdentity()
	return nil
}

func (ids meterIDs) complete() bool { return ids.serverID != "" && ids.deviceID != "" }

func (e retainedEntity) observed(ids meterIDs) meterIDs {
	if e.registryID != "" {
		return meterIDs{discovery.RawToken(ids.serverID), discovery.RawToken(ids.deviceID)}
	}
	return ids
}

func (m *MQTTSink) resolveRawIdentity() {
	m.awaitingAlias = false
	if !m.rawIdentity() {
		m.awaitingAliasLogged = false
		m.device.RegistryID = ""
		return
	}
	m.device.RegistryID = discovery.RawIdentifier(m.prefix, m.meterIDs.serverID, m.meterIDs.deviceID)
	if m.meterIDs.complete() {
		m.awaitingAliasLogged = false
		return
	}
	// A complete config for the same legacy key can disqualify an older
	// singleton belonging to that owner. Other plausible owners still matter.
	contradicted := map[string]bool{}
	for _, e := range m.history {
		if e.globalRaw && e.meterIDs.complete() && m.sameBridge(e) {
			_, conflict := e.compare(e.observed(m.meterIDs))
			if conflict {
				contradicted[e.serial] = true
			}
		}
	}
	for _, e := range m.history {
		if e.legacy || e.serial == m.retiredSerial || !m.sameBridge(e) || e.meterIDs == (meterIDs{}) || (e.globalRaw && contradicted[e.serial]) {
			continue
		}
		ids := e.observed(m.meterIDs)
		_, conflict := e.compare(ids)
		if !conflict && e.meterIDs != ids {
			m.setAwaitingAlias("partial raw meter ID cannot confirm the retained owner; waiting for a comparable pair")
			return
		}
	}
	m.awaitingAliasLogged = false
}

// A global raw entity can be reused only when its own historic config and
// the single retained power_total topic corroborate the same pair and source.
func (m *MQTTSink) ownsLegacy(e retainedEntity) bool {
	if !e.globalRaw || !e.meterIDs.complete() {
		return false
	}
	anchorTopic := discovery.ConfigTopic(m.discoveryPrefix, "power_total", discovery.Sensors["power_total"], discovery.Device{MeterSerial: e.serial})
	anchor, ok := m.history[anchorTopic]
	if !ok || !anchor.globalRaw || !anchor.meterIDs.complete() {
		return false
	}
	if (e.registryID == "") == (anchor.registryID == "") {
		return e.meterIDs == anchor.meterIDs
	}
	if e.registryID != "" {
		return e.meterIDs == e.observed(anchor.meterIDs)
	}
	return anchor.meterIDs == anchor.observed(e.meterIDs)
}

func (m *MQTTSink) entityDevice(name string, spec discovery.SensorSpec) discovery.Device {
	dev := m.device
	if dev.RegistryID == "" || !m.meterIDs.complete() {
		return dev
	}
	for _, serial := range []string{m.meterIDs.serverID, m.meterIDs.deviceID} {
		topic := discovery.ConfigTopic(m.discoveryPrefix, name, spec, discovery.Device{MeterSerial: serial})
		e, ok := m.history[topic]
		if ok && e.meterIDs == e.observed(m.meterIDs) && m.ownsLegacy(e) {
			dev.MeterSerial, dev.EntitySerial = serial, serial
			break
		}
	}
	return dev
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

type pendingAction int

const (
	pendingKeep pendingAction = iota
	pendingDrop
	pendingRefresh
	pendingRetract
)

func (m *MQTTSink) classifyPending(entity retainedEntity, hostID, euiID string) pendingAction {
	switch {
	case entity.legacy:
		if entity.serial != hostID && (m.legacyEUI == "" || entity.serial != euiID) {
			if m.legacyEUI != "" {
				return pendingDrop
			}
			return pendingKeep
		}
		return pendingRetract
	case m.device.MeterSerial == "":
		return pendingKeep
	case entity.globalRaw && !m.ownsLegacy(entity):
		// A different source may own the global key. Keep it until stronger
		// retained evidence arrives or its operator removes it.
		return pendingKeep
	case cmp.Or(entity.registryID, entity.serial) == m.device.Identifier() || (entity.globalRaw && m.meterIDs.complete() && entity.meterIDs == entity.observed(m.meterIDs)):
		return pendingRefresh
	case !m.sameBridge(entity):
		return pendingDrop
	}
	if !entity.legacy && m.rawIdentity() && !m.meterIDs.complete() {
		_, conflict := entity.compare(entity.observed(m.meterIDs))
		if !conflict {
			return pendingKeep
		}
	}
	return pendingRetract
}

func (m *MQTTSink) retractPending(ctx context.Context, retractAnchors bool) error {
	hostID := (discovery.LegacyBridgeDevice{Host: m.device.BridgeHost}).Identifier()
	euiID := (discovery.LegacyBridgeDevice{EUI: m.legacyEUI}).Identifier()
	for topic, entity := range m.pending {
		isAnchor := entity.globalRaw && entity.name == "power_total"
		if isAnchor != retractAnchors {
			continue
		}
		switch m.classifyPending(entity, hostID, euiID) {
		case pendingDrop:
			delete(m.pending, topic)
		case pendingRetract:
			if err := m.publish(ctx, topic, true, ""); err != nil {
				return err
			}
			delete(m.pending, topic)
			delete(m.history, topic)
		}
	}
	return nil
}

func (m *MQTTSink) clearStaleConfigs(ctx context.Context) error {
	// Retract dependent global sensors while their power_total anchor still
	// confirms ownership in m.history, even across retries.
	if err := m.retractPending(ctx, false); err != nil {
		return err
	}
	if err := m.retractPending(ctx, true); err != nil {
		return err
	}
	hostID := (discovery.LegacyBridgeDevice{Host: m.device.BridgeHost}).Identifier()
	euiID := (discovery.LegacyBridgeDevice{EUI: m.legacyEUI}).Identifier()
	for topic, entity := range m.pending {
		if m.classifyPending(entity, hostID, euiID) != pendingRefresh {
			continue
		}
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
	}
	return nil
}
