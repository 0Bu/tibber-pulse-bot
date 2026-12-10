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

// MQTT has no end-of-replay marker. A second retained config can contradict
// an apparent match at any point in the startup window.
func (m *MQTTSink) recoverDiscoveryIdentity(ctx context.Context, state map[string]any) error {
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
	if m.restoreIdentity() && m.identityUncertain {
		// Late replay may corroborate a raw ID in this telegram.
		m.observeMeter(state)
	}
	return nil
}

type ownerEvidence struct {
	matched, contradicted bool
	unlinked, collides    bool
	untypedAlias          bool
}

func (e ownerEvidence) corroborated() bool {
	return !e.contradicted && (e.matched || e.untypedAlias)
}

// A meter can have both old singleton and newer pair configs. Consider them
// together when selecting a history and when deciding whether to retract it.
func (m *MQTTSink) historyEvidence() map[string]ownerEvidence {
	if !m.rawIdentity() {
		return nil
	}
	owners := map[string]ownerEvidence{}
	for _, e := range m.history {
		if e.legacy || e.serial == m.retiredSerial {
			continue
		}
		v := owners[e.serial]
		literal := e.serial == m.wireIDs.serverID || e.serial == m.wireIDs.deviceID
		if e.meterIDs == (meterIDs{}) {
			v.untypedAlias = v.untypedAlias || literal
		} else {
			matches, conflicts := e.compare(m.wireIDs)
			v.matched = v.matched || matches
			v.contradicted = v.contradicted || conflicts
			if !matches && !conflicts {
				v.unlinked = v.unlinked || m.sameBridge(e)
				v.collides = v.collides || literal || e.serial == m.device.MeterSerial
			}
		}
		owners[e.serial] = v
	}
	return owners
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
	for serial, owner := range m.historyEvidence() {
		if owner.unlinked && !owner.matched && !owner.contradicted {
			m.setAwaitingAlias("retained meter and current telegram have no comparable ID; waiting for another identifier")
			return false
		}
		blocked[serial] = owner.contradicted || (owner.collides && !owner.matched)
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
	owners := m.historyEvidence()
	var retracted []string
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
			if owners[entity.serial].corroborated() {
				// This is another corroborated history of the same meter.
				delete(m.pending, topic)
				continue
			}
			if !owners[entity.serial].contradicted && (m.wireIDs.serverID == "" || m.wireIDs.deviceID == "") {
				// A legacy key or a typed singleton could be the unseen alias.
				continue
			}
		}
		if err := m.publish(ctx, topic, true, ""); err != nil {
			return err
		}
		retracted = append(retracted, topic)
	}
	// Keep the evidence for the entire batch if a later tombstone needs a
	// retry. An already acknowledged tombstone is safe to send again.
	for _, topic := range retracted {
		delete(m.pending, topic)
		delete(m.history, topic)
	}
	return nil
}
