package output

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"strings"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
)

// The broker's retained configs are the inventory across process restarts.
// MQTT does not signal the end of replay, so keep the subscription open and
// reconcile late arrivals on subsequent readings and diagnostics.
type retainedEntity struct {
	serial     string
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
	})
	select {
	case <-timeout.Done():
		return timeout.Err()
	case <-token.Done():
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("mqtt: subscribe %s: %w", filter, err)
	}
	if st, ok := token.(*mqtt.SubscribeToken); ok && st.Result()[filter] >= 0x80 {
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
		} `json:"device"`
	}
	path, ok := strings.CutPrefix(topic, m.discoveryPrefix+"/")
	parts := strings.Split(path, "/")
	if !ok || len(parts) != 3 || parts[2] != "config" ||
		(parts[0] != "sensor" && parts[0] != "binary_sensor") ||
		(!strings.HasPrefix(parts[1], "tibber_pulse_") && !strings.HasPrefix(parts[1], discovery.BridgePrefix)) {
		return retainedEntity{}, false
	}
	if json.Unmarshal(payload, &cfg) != nil || cfg.UniqueID != parts[1] || len(cfg.Device.Identifiers) != 1 || cfg.Device.Identifiers[0] == "" {
		return retainedEntity{}, false
	}
	serial := cfg.Device.Identifiers[0]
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
			return retainedEntity{serial: serial, name: name, diagnostic: diagnostic}, true
		}
	}
	return retainedEntity{}, false
}

func (m *MQTTSink) clearStaleConfigs(ctx context.Context) error {
	// The MQTT callback must stay free to receive messages while this
	// goroutine waits for broker acknowledgements.
	m.replayMu.Lock()
	if m.pending == nil {
		m.pending = m.retained
	} else {
		maps.Copy(m.pending, m.retained)
	}
	m.retained = nil
	m.replayMu.Unlock()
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
		}
		if err := m.publish(ctx, topic, true, ""); err != nil {
			return err
		}
		delete(m.pending, topic)
	}
	return nil
}
