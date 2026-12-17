package output

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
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
	fromReplay bool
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
	m.retractedAnchors = nil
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
		if len(msg.Payload()) != 0 {
			// A republished anchor, including one from a different source,
			// supersedes our prior retraction of that global key.
			delete(m.retractedAnchors, topic)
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
		entity.fromReplay = msg.Retained()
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
	if json.Unmarshal(payload, &cfg) != nil || cfg.UniqueID != parts[1] {
		return retainedEntity{}, false
	}
	entity, ok := parseRetainedDevice(cfg.Device.Identifiers, cfg.Device.Serial, cfg.Device.URL, m.prefix)
	if !ok {
		return retainedEntity{}, false
	}
	if strings.HasPrefix(entity.serial, discovery.BridgePrefix) {
		name, ok := strings.CutPrefix(cfg.UniqueID, entity.serial+"_")
		if !ok || name == "" || cfg.StateTopic != m.prefix+"/bridge/"+name {
			return retainedEntity{}, false
		}
		return retainedEntity{serial: entity.serial, legacy: true}, true
	}
	diagnostic := cfg.StateTopic == m.prefix+"/diagnostics"
	specs := discovery.Sensors
	if diagnostic {
		specs = discovery.Diagnostics
	} else if cfg.StateTopic != m.prefix+"/readings" {
		return retainedEntity{}, false
	}
	return m.matchRetainedSensor(topic, entity, diagnostic, specs)
}

func parseRetainedDevice(identifiers []string, serialNumber, bridgeURL, topicPrefix string) (retainedEntity, bool) {
	if len(identifiers) == 0 || len(identifiers) > 2 || identifiers[0] == "" {
		return retainedEntity{}, false
	}
	serial := identifiers[0]
	entity := retainedEntity{serial: serial, bridgeURL: bridgeURL}
	if strings.HasPrefix(serial, "raw_") {
		server, device, ok := discovery.ParseRawIdentifier(serial, topicPrefix)
		token := discovery.RawToken(serialNumber)
		if !ok || len(identifiers) != 1 || serialNumber == "" || (token != server && token != device && serialNumber != server && serialNumber != device) {
			return retainedEntity{}, false
		}
		entity.registryID = serial
		entity.serial = serialNumber
		entity.meterIDs = meterIDs{server, device}
		return entity, true
	}
	if len(identifiers) == 2 {
		pair, ok := strings.CutPrefix(identifiers[1], meterIDPrefix)
		server, device, split := strings.Cut(pair, ":")
		if !ok || !split || (server == "" && device == "") || strings.Contains(device, ":") || (serial != server && serial != device) {
			return retainedEntity{}, false
		}
		entity.meterIDs = meterIDs{server, device}
	}
	return entity, true
}

func (m *MQTTSink) matchRetainedSensor(topic string, entity retainedEntity, diagnostic bool, specs map[string]discovery.SensorSpec) (retainedEntity, bool) {
	dev := discovery.Device{MeterSerial: entity.serial, RegistryID: entity.registryID}
	for name, spec := range specs {
		if discovery.ConfigTopic(m.discoveryPrefix, name, spec, dev) == topic {
			entity.name, entity.diagnostic = name, diagnostic
			entity.globalRaw = entity.registryID == "" && (entity.meterIDs != (meterIDs{}) || isHexString(entity.serial))
			return entity, true
		}
		if entity.registryID != "" {
			// A migrated entity retains its old unique ID and now uses the
			// source-qualified device identifier and state guard.
			legacy := discovery.Device{MeterSerial: entity.serial}
			if discovery.ConfigTopic(m.discoveryPrefix, name, spec, legacy) == topic {
				entity.name, entity.diagnostic, entity.globalRaw = name, diagnostic, true
				return entity, true
			}
		}
	}
	return retainedEntity{}, false
}

func isHexString(s string) bool {
	return s != "" && strings.Trim(s, "0123456789abcdefABCDEF") == ""
}

func (m *MQTTSink) collectRetained() {
	// The MQTT callback must stay free to receive messages while this
	// goroutine waits for broker acknowledgements.
	m.replayMu.Lock()
	for topic, entity := range m.retained {
		if entity.serial == "" {
			for name, tracked := range m.entityTopics {
				if tracked.topic == topic {
					delete(m.entityTopics, name)
					delete(m.readingsDiscovered, name)
					delete(m.diagnosticsDiscovered, name)
				}
			}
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

func (e retainedEntity) guard(prefix string) string {
	if e.registryID != "" {
		return e.registryID
	}
	if e.globalRaw && e.meterIDs != (meterIDs{}) {
		return discovery.RawIdentifier(prefix, e.serverID, e.deviceID)
	}
	return e.serial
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
		if e.legacy || e.guard(m.prefix) == m.retiredGuard || !m.sameBridge(e) || e.meterIDs == (meterIDs{}) || (e.globalRaw && contradicted[e.serial]) {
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

func (m *MQTTSink) anchorTopic(serial string) string {
	return discovery.ConfigTopic(m.discoveryPrefix, "power_total", discovery.Sensors["power_total"], discovery.Device{MeterSerial: serial})
}

// A global raw entity can be reused only when its own historic config and
// the single retained power_total topic corroborate the same pair and source.
func (m *MQTTSink) ownsLegacy(e retainedEntity) bool {
	if !e.globalRaw || !e.meterIDs.complete() {
		return false
	}
	anchorTopic := m.anchorTopic(e.serial)
	anchor, ok := m.history[anchorTopic]
	if !ok || !anchor.globalRaw || !anchor.meterIDs.complete() {
		return false
	}
	return e.samePair(anchor)
}

func (e retainedEntity) samePair(anchor retainedEntity) bool {
	if (e.registryID == "") == (anchor.registryID == "") {
		return e.meterIDs == anchor.meterIDs
	}
	if e.registryID != "" {
		return e.meterIDs == e.observed(anchor.meterIDs)
	}
	return anchor.meterIDs == anchor.observed(e.meterIDs)
}

// A retained sensor can arrive after this client acknowledged removal of its
// historic anchor. That proof only authorizes cleanup in the same subscription
// and for the same successor; it never authorizes publishing a global config.
func (m *MQTTSink) retiredDependent(entity retainedEntity) bool {
	if !entity.fromReplay || entity.name == "power_total" || !entity.meterIDs.complete() || !m.sameBridge(entity) {
		return false
	}
	topic := m.anchorTopic(entity.serial)
	m.replayMu.Lock()
	defer m.replayMu.Unlock()
	anchor, ok := m.retractedAnchors[topic]
	return ok && entity.samePair(anchor)
}

func (e retainedEntity) isGlobalAnchor() bool {
	return e.globalRaw && e.name == "power_total"
}

var errRetainedChanged = errors.New("retained inventory changed during cleanup")

func (m *MQTTSink) retractConfig(ctx context.Context, topic string, entity retainedEntity) error {
	anchor := entity.isGlobalAnchor()
	m.replayMu.Lock()
	_, changed := m.retained[topic]
	if entity.globalRaw && !changed {
		_, changed = m.retained[m.anchorTopic(entity.serial)]
	}
	if changed {
		// A callback received newer ownership evidence while we waited for
		// another publish. Reconcile it before issuing this tombstone.
		m.replayMu.Unlock()
		return errRetainedChanged
	}
	if anchor {
		if m.retractedAnchors == nil {
			m.retractedAnchors = make(map[string]retainedEntity)
		}
		m.retractedAnchors[topic] = entity
	}
	m.replayMu.Unlock()
	err := m.publish(ctx, topic, true, "")
	if err != nil {
		if anchor {
			m.replayMu.Lock()
			delete(m.retractedAnchors, topic)
			m.replayMu.Unlock()
		}
		return err
	}
	delete(m.pending, topic)
	delete(m.history, topic)
	return nil
}

func (m *MQTTSink) ownsTrackedLegacy(e retainedEntity) bool {
	return m.ownsLegacy(e) && e.guard(m.prefix) == m.discoverySerial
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

func (m *MQTTSink) legacyBridgeIDs() (hostID, euiID string) {
	return (discovery.LegacyBridgeDevice{Host: m.device.BridgeHost}).Identifier(),
		(discovery.LegacyBridgeDevice{EUI: m.legacyEUI}).Identifier()
}

func (m *MQTTSink) classifyPending(entity retainedEntity, hostID, euiID string) pendingAction {
	switch {
	case entity.legacy:
		if entity.serial == hostID || (m.legacyEUI != "" && entity.serial == euiID) {
			return pendingRetract
		}
		if m.legacyEUI != "" {
			return pendingDrop
		}
		return pendingKeep
	case m.device.MeterSerial == "":
		return pendingKeep
	case entity.globalRaw && !m.ownsLegacy(entity):
		if m.retiredDependent(entity) {
			return pendingRetract
		}
		// A different source may own the global key. Keep it until stronger
		// retained evidence arrives or its operator removes it.
		return pendingKeep
	case cmp.Or(entity.registryID, entity.serial) == m.device.Identifier():
		return pendingRefresh
	case entity.globalRaw && m.rawIdentity() && m.meterIDs.complete() && entity.meterIDs == entity.observed(m.meterIDs):
		// Only a raw identity reuses the corroborated global entity topic.
		// A newly identified FNN meter announces its own serial's topic.
		return pendingRefresh
	case !m.sameBridge(entity):
		return pendingDrop
	}
	if m.rawIdentity() && !m.meterIDs.complete() {
		_, conflict := entity.compare(entity.observed(m.meterIDs))
		if !conflict {
			return pendingKeep
		}
	}
	return pendingRetract
}

func (m *MQTTSink) retractPending(ctx context.Context, retractAnchors bool) error {
	hostID, euiID := m.legacyBridgeIDs()
	for topic, entity := range m.pending {
		if entity.isGlobalAnchor() != retractAnchors {
			continue
		}
		switch m.classifyPending(entity, hostID, euiID) {
		case pendingDrop:
			delete(m.pending, topic)
		case pendingRetract:
			if err := m.retractConfig(ctx, topic, entity); err != nil {
				return err
			}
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
	hostID, euiID := m.legacyBridgeIDs()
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
