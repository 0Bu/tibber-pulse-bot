package output

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
	"github.com/0Bu/tibber-pulse-bot/internal/pulse"
	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

// Sink consumes a batch of readings produced by one Pulse poll.
type Sink interface {
	Publish(ctx context.Context, readings []sml.Reading) error
	Close()
}

// --- stdout sink ---------------------------------------------------------

type StdoutSink struct {
	w io.Writer
}

func NewStdoutSink(w io.Writer) *StdoutSink { return &StdoutSink{w: w} }

func (s *StdoutSink) Publish(_ context.Context, readings []sml.Reading) error {
	ts := time.Now().Format(time.RFC3339)
	var block strings.Builder
	fmt.Fprintf(&block, "--- %s (%d readings) ---\n", ts, len(readings))
	for _, r := range readings {
		name := r.Name
		if name == "" {
			name = r.OBIS
		}
		fmt.Fprintf(&block, "  %-22s %s = %s\n", name, r.OBIS, readingText(r, " "))
	}
	_, err := io.WriteString(s.w, block.String())
	return err
}

func readingText(r sml.Reading, unitSeparator string) string {
	switch {
	case r.Bool != nil:
		return strconv.FormatBool(*r.Bool)
	case r.EmptyOctets:
		return `""`
	case r.Raw != "":
		return r.Raw
	default:
		return fmt.Sprintf("%.3f%s%s", r.Value, unitSeparator, r.Unit)
	}
}

func (s *StdoutSink) Close() {}

// --- compact one-line stdout sink ---------------------------------------

// CompactStdoutSink prints one line per publish, container-log friendly.
// Format: "15:04:05 P=3.000W Eimp=2423174.800Wh Eexp=253615.500Wh"
type CompactStdoutSink struct {
	w    io.Writer
	keys []string // ordered list of names to include; others are dropped
}

func NewCompactStdoutSink(w io.Writer) *CompactStdoutSink {
	return &CompactStdoutSink{
		w: w,
		keys: []string{
			"power_total",
			"power_l1", "power_l2", "power_l3",
			"energy_import_total", "energy_export_total",
			"voltage_l1", "voltage_l2", "voltage_l3",
			"current_l1", "current_l2", "current_l3",
			"frequency",
		},
	}
}

func (s *CompactStdoutSink) Publish(_ context.Context, readings []sml.Reading) error {
	idx := make(map[string]sml.Reading, len(readings))
	for _, r := range readings {
		if r.Name != "" {
			idx[r.Name] = r
		}
	}
	var b strings.Builder
	b.WriteString(time.Now().Format("15:04:05"))
	for _, k := range s.keys {
		r, ok := idx[k]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, " %s=%s", short(k), readingText(r, ""))
	}
	b.WriteByte('\n')
	_, err := s.w.Write([]byte(b.String()))
	return err
}

func (s *CompactStdoutSink) Close() {}

// short produces compact column headers for the one-line output.
func short(k string) string {
	switch k {
	case "power_total":
		return "P"
	case "power_l1":
		return "P1"
	case "power_l2":
		return "P2"
	case "power_l3":
		return "P3"
	case "energy_import_total":
		return "Eimp"
	case "energy_export_total":
		return "Eexp"
	case "voltage_l1":
		return "U1"
	case "voltage_l2":
		return "U2"
	case "voltage_l3":
		return "U3"
	case "current_l1":
		return "I1"
	case "current_l2":
		return "I2"
	case "current_l3":
		return "I3"
	case "frequency":
		return "f"
	}
	return k
}

// --- tee sink (fan-out) -------------------------------------------------

// TeeSink publishes to all wrapped sinks, returning the first error but
// always invoking every sink (so a slow MQTT broker doesn't suppress logs).
type TeeSink struct{ sinks []Sink }

func NewTeeSink(sinks ...Sink) *TeeSink { return &TeeSink{sinks: sinks} }

func (t *TeeSink) Publish(ctx context.Context, readings []sml.Reading) error {
	var firstErr error
	for _, s := range t.sinks {
		if err := s.Publish(ctx, readings); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *TeeSink) Close() {
	for _, s := range t.sinks {
		s.Close()
	}
}

// --- MQTT sink -----------------------------------------------------------

type announcedTopic struct {
	topic    string
	historic bool
}

type MQTTSink struct {
	client mqtt.Client
	prefix string

	discoveryPrefix        string
	availabilityTopic      string
	readingsExpireAfter    int
	diagnosticsExpireAfter int
	mu                     sync.Mutex
	readingsDiscovered     map[string]bool
	diagnosticsDiscovered  map[string]bool
	entityTopics           map[string]announcedTopic
	subscribed             bool
	closed                 bool
	onlinePending          bool
	meterIDs
	identityUncertain   bool
	retiredGuard        string // source-qualified identity last superseded in this process
	discoverySerial     string // identity owning readingsDiscovered and diagnosticsDiscovered
	initialReplayWait   time.Duration
	replayChecked       bool
	replayDenied        bool
	awaitingAlias       bool
	awaitingAliasLogged bool
	replayMu            sync.Mutex
	replayGeneration    uint64
	retractedAnchors    map[string]retainedEntity // protected by replayMu
	retractedFor        string                    // active meter for this cleanup
	retained            map[string]retainedEntity
	pending             map[string]retainedEntity
	history             map[string]retainedEntity
	device              discovery.Device
	diagnostics         map[string]any
	legacyEUI           string
}

func NewMQTTSink(host string, port int, clientID, topicPrefix, discoveryPrefix string, readingsExpireAfter, diagnosticsExpireAfter int) (*MQTTSink, error) {
	availabilityTopic := strings.TrimRight(topicPrefix, "/") + "/status"
	m := &MQTTSink{
		prefix:                 strings.TrimRight(topicPrefix, "/"),
		discoveryPrefix:        strings.TrimRight(discoveryPrefix, "/"),
		availabilityTopic:      availabilityTopic,
		readingsExpireAfter:    readingsExpireAfter,
		diagnosticsExpireAfter: diagnosticsExpireAfter,
		readingsDiscovered:     map[string]bool{},
		diagnosticsDiscovered:  map[string]bool{},
		onlinePending:          true,
		initialReplayWait:      time.Second,
	}
	opts := mqtt.NewClientOptions().
		AddBroker("tcp://"+net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))).
		SetClientID(clientID).
		SetAutoReconnect(true).
		SetConnectTimeout(10*time.Second).
		SetWriteTimeout(publishTimeout).
		SetCleanSession(true).
		SetWill(availabilityTopic, "offline", 1, true).
		SetOnConnectHandler(func(client mqtt.Client) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.closed {
				return
			}
			m.markForReannounce()
			m.subscribed = false
			m.onlinePending = true
			if err := m.publishAvailability(context.Background()); err != nil {
				log.Printf("mqtt availability: %v", err)
			}
		})

	// Assign before Connect: paho starts the OnConnect goroutine before the
	// connect token completes, and that handler publishes through m.client.
	m.client = mqtt.NewClient(opts)
	t := m.client.Connect()
	if !t.WaitTimeout(10 * time.Second) {
		// Stop a connect that would still complete and publish "online" for a
		// sink the caller never receives.
		m.client.Disconnect(0)
		return nil, fmt.Errorf("mqtt: connect timeout to %s:%d", host, port)
	}
	if err := t.Error(); err != nil {
		return nil, fmt.Errorf("mqtt: connect %s:%d: %w", host, port, err)
	}
	return m, nil
}

// SetBridgeHost records the bridge URL shown on the combined HA device.
func (m *MQTTSink) SetBridgeHost(host string) {
	m.mu.Lock()
	host = strings.TrimSpace(host)
	for _, prefix := range []string{"http://", "https://", "ws://", "wss://"} {
		if strings.HasPrefix(strings.ToLower(host), prefix) {
			host = host[len(prefix):]
			break
		}
	}
	m.device.BridgeHost = strings.TrimRight(host, "/")
	m.mu.Unlock()
}

// SetExpireAfter changes expire_after of the reading and diagnostic entities,
// e.g. after push mode fell back to polling, and re-announces them on their
// next publish so Home Assistant picks up the new values.
func (m *MQTTSink) SetExpireAfter(readings, diagnostics int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readingsExpireAfter != readings || m.diagnosticsExpireAfter != diagnostics {
		m.readingsExpireAfter = readings
		m.diagnosticsExpireAfter = diagnostics
		m.markForReannounce()
	}
}

// markForReannounce makes every announced entity publish its config again.
// The names stay in the maps (as false) because they are also the record of
// which configs to retract when the meter serial changes. Caller holds m.mu.
func (m *MQTTSink) markForReannounce() {
	for name := range m.readingsDiscovered {
		m.readingsDiscovered[name] = false
	}
	for name := range m.diagnosticsDiscovered {
		m.diagnosticsDiscovered[name] = false
	}
}

func (m *MQTTSink) Publish(ctx context.Context, readings []sml.Reading) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := readingState(readings)
	if m.discoveryPrefix != "" {
		// Record the identity even when MQTT is temporarily unavailable. The
		// next telegram may contain measurements without any identifier.
		m.observeMeter(state)
	}
	if err := m.publishAvailability(ctx); err != nil {
		return err
	}
	if m.discoveryPrefix != "" {
		if err := m.reconcileDiscovery(ctx); err != nil {
			return err
		}
		if !m.identityUncertain && !m.awaitingAlias && m.device.MeterSerial != "" {
			state["meter_serial"] = m.device.Identifier()
			if err := m.announceValues(ctx, state, discovery.Sensors, m.readingsDiscovered, "/readings", m.readingsExpireAfter); err != nil {
				return err
			}
			if err := m.announceDiagnostics(ctx); err != nil {
				return err
			}
		}
	}
	return m.publishState(ctx, "/readings", state)
}

func (m *MQTTSink) publishState(ctx context.Context, suffix string, state map[string]any) error {
	payload, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("mqtt: encode %s: %w", suffix, err)
	}
	return m.publish(ctx, m.prefix+suffix, false, payload)
}

// readingState collapses one SML telegram into a single JSON document. Known
// readings are top-level fields; unknown OBIS values stay available in a nested
// object without creating an unbounded set of MQTT topics.
func readingState(readings []sml.Reading) map[string]any {
	out := make(map[string]any, len(readings))
	unknown := map[string]any{}
	for _, r := range readings {
		var value any = r.Value
		if r.Bool != nil {
			value = *r.Bool
		} else if r.Raw != "" || r.EmptyOctets {
			value = r.Raw
		}
		if r.Name != "" {
			if r.Name == "manufacturer" {
				if str, ok := value.(string); !ok || !isCleanManufacturer(str) {
					continue
				}
			}
			out[r.Name] = value
			continue
		}
		unknown[r.OBIS] = value
	}
	if len(unknown) > 0 {
		out["obis"] = unknown
	}
	return out
}

type meterIDs struct{ serverID, deviceID string }

func (ids meterIDs) compare(other meterIDs) (matches, conflicts bool) {
	s := ids.serverID != "" && other.serverID != ""
	d := ids.deviceID != "" && other.deviceID != ""
	return (s && ids.serverID == other.serverID) || (d && ids.deviceID == other.deviceID),
		(s && ids.serverID != other.serverID) || (d && ids.deviceID != other.deviceID)
}

func (ids meterIDs) besides(excluded string) string {
	if ids.serverID != excluded && ids.serverID != "" {
		return ids.serverID
	}
	if ids.deviceID != excluded {
		return ids.deviceID
	}
	return ""
}

// observeMeter tracks the meter indicated by the stream, independently of
// which discovery publications the broker has acknowledged.
func (m *MQTTSink) observeMeter(state map[string]any) {
	serial, _ := state["meter_serial"].(string)
	server, _ := state["server_id"].(string)
	device, _ := state["device_id"].(string)
	if serial == "" && server == "" && device == "" {
		return
	}
	current := meterIDs{server, device}
	matches, changes := current.compare(m.meterIDs)
	replacement := changes && !matches
	if serial == "" && m.awaitingAlias && !matches && !changes {
		// Reconsider this telegram on its own. It may now match a retained
		// owner, but two single IDs in separate telegrams cannot prove a pair.
		m.meterIDs = meterIDs{}
		serial = cmp.Or(server, device)
		m.device.MeterSerial = serial
		m.device.Manufacturer = ""
	}
	if serial == "" {
		switch {
		case m.rawIdentity() && (replacement || current.complete() && changes):
			// Raw keys include the ID type. A confirmed replacement may use its
			// predecessor's device ID as its server ID (or vice versa).
			serial = cmp.Or(server, device)
			m.retiredGuard = m.device.Identifier()
			m.meterIDs = meterIDs{}
			m.device.Manufacturer = ""
		case replacement:
			serial = current.besides(m.device.MeterSerial)
			if serial == "" {
				m.identityUncertain = true
				return
			}
		case m.device.MeterSerial == "":
			serial = cmp.Or(server, device)
		case matches && !changes:
			serial = m.device.MeterSerial
		default:
			// A new kind of ID alone could be an alias or a replacement.
			// Likewise, two known ID types can give conflicting evidence.
			// Keep raw data flowing without assigning it to the old meter.
			m.identityUncertain = true
			return
		}
	}
	m.identityUncertain = false
	if serial != m.device.MeterSerial {
		// An authoritative serial can upgrade a fallback identifier for this
		// same meter. A confirmed replacement must shed its predecessor's aliases.
		if !matches || changes {
			m.retiredGuard = m.device.Identifier()
			m.meterIDs = meterIDs{}
		}
		m.device.MeterSerial = serial
		m.device.Manufacturer = ""
	}
	if server != "" {
		m.serverID = server
	}
	if device != "" {
		m.deviceID = device
	}
	if name, ok := state["manufacturer"].(string); ok && isCleanManufacturer(name) && name != m.device.Manufacturer {
		m.device.Manufacturer = name
		m.markForReannounce()
	}
}

func (m *MQTTSink) rawIdentity() bool {
	return m.device.MeterSerial != "" && (m.device.MeterSerial == m.serverID || m.device.MeterSerial == m.deviceID)
}

func (m *MQTTSink) reconcileDiscovery(ctx context.Context) error {
	if err := m.prepareDiscovery(ctx); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.recoverDiscoveryIdentity(ctx); err != nil {
			return err
		}
		if m.identityUncertain || m.awaitingAlias {
			return nil
		}
		if err := m.reconcileMeter(ctx); err != errRetainedChanged {
			return err
		}
	}
}

func (m *MQTTSink) reconcileMeter(ctx context.Context) error {
	if m.retractedFor != m.device.Identifier() {
		// Completing a raw pair or recognizing its FNN serial can change
		// the guard. Keep the cleanup proof only if the full pair confirms
		// every typed ID that identified the previous successor.
		server, device, wasRaw := discovery.ParseRawIdentifier(m.retractedFor, m.prefix)
		sameSuccessor := wasRaw && m.meterIDs.complete() &&
			(server == "" || server == discovery.RawToken(m.serverID)) &&
			(device == "" || device == discovery.RawToken(m.deviceID))
		if !sameSuccessor {
			m.replayMu.Lock()
			m.retractedAnchors = nil
			m.replayMu.Unlock()
		}
		m.retractedFor = m.device.Identifier()
	}
	if m.discoverySerial != m.device.Identifier() {
		for name, entity := range m.entityTopics {
			if name == "power_total" && entity.historic {
				continue
			}
			if entity.historic && !m.ownsTrackedLegacy(m.history[entity.topic]) {
				continue
			}
			if err := m.retractConfig(ctx, entity.topic, m.history[entity.topic]); err != nil {
				return err
			}
			delete(m.entityTopics, name)
			delete(m.pending, entity.topic)
			delete(m.history, entity.topic)
		}
		if anchor, ok := m.entityTopics["power_total"]; ok && anchor.historic {
			// Retract late-replayed dependent sensors before removing the shared
			// power_total anchor from m.history.
			if err := m.retractPending(ctx, false); err != nil {
				return err
			}
			if m.ownsTrackedLegacy(m.history[anchor.topic]) {
				if err := m.retractConfig(ctx, anchor.topic, m.history[anchor.topic]); err != nil {
					return err
				}
				delete(m.pending, anchor.topic)
				delete(m.history, anchor.topic)
			}
		}
		clear(m.entityTopics)
		clear(m.readingsDiscovered)
		clear(m.diagnosticsDiscovered)
		m.discoverySerial = m.device.Identifier()
	}
	return m.clearStaleConfigs(ctx)
}

func isCleanManufacturer(s string) bool {
	if len(s) < 2 || len(s) > 8 {
		return false
	}
	for _, c := range s {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

func (m *MQTTSink) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.client == nil {
		return
	}
	m.closed = true
	if err := m.publish(context.Background(), m.availabilityTopic, true, "offline"); err != nil {
		log.Printf("mqtt availability: %v", err)
	}
	m.client.Disconnect(500)
}

// BridgeUpdate bundles the three bridge data sources used by the reduced
// diagnostics set. Node and Status may be nil when an endpoint fails.
type BridgeUpdate struct {
	Metrics pulse.Metrics
	Node    *pulse.Node
	Status  *pulse.Status
}

// PublishBridgeUpdate publishes the reduced bridge health document under one
// diagnostics topic and groups its HA entities with the meter readings.
func (m *MQTTSink) PublishBridgeUpdate(ctx context.Context, u BridgeUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.device.BridgeHost == "" {
		return fmt.Errorf("bridge host not set")
	}
	if err := m.publishAvailability(ctx); err != nil {
		return err
	}
	values := diagnosticState(u)
	m.diagnostics = values
	if u.Node != nil && u.Node.EUI != "" {
		m.legacyEUI = u.Node.EUI
	}
	if m.discoveryPrefix != "" {
		if err := m.reconcileDiscovery(ctx); err != nil {
			return err
		}
		if !m.identityUncertain && !m.awaitingAlias && m.device.MeterSerial != "" {
			if err := m.announceDiagnostics(ctx); err != nil {
				return err
			}
			values["meter_serial"] = m.device.Identifier()
		}
	}
	return m.publishState(ctx, "/diagnostics", values)
}

func diagnosticState(u BridgeUpdate) map[string]any {
	m := u.Metrics
	out := map[string]any{}
	if m.BatteryVoltage != nil {
		out["bridge_battery_voltage"] = *m.BatteryVoltage
	}
	if m.Temperature != nil {
		out["bridge_temperature"] = *m.Temperature
	}
	if m.AvgRSSI != nil {
		out["meter_link_rssi"] = *m.AvgRSSI
	}
	if m.MeterCorruptCountRecv != nil {
		out["corrupt_readings"] = *m.MeterCorruptCountRecv
	}
	if n := u.Node; n != nil {
		if n.Available != nil {
			out["bridge_available"] = *n.Available
		}
		if n.LastDataMS != nil {
			out["last_data_age"] = float64(*n.LastDataMS) / 1000
		}
	}
	if s := u.Status; s != nil && s.WiFi.RSSI != nil {
		out["wifi_rssi"] = *s.WiFi.RSSI
	}
	return out
}

func (m *MQTTSink) announceDiagnostics(ctx context.Context) error {
	return m.announceValues(ctx, m.diagnostics, discovery.Diagnostics, m.diagnosticsDiscovered, "/diagnostics", m.diagnosticsExpireAfter)
}

func (m *MQTTSink) announceValues(ctx context.Context, values map[string]any, specs map[string]discovery.SensorSpec, announced map[string]bool, suffix string, expiry int) error {
	for name := range values {
		spec, ok := specs[name]
		if !ok {
			continue
		}
		dev := m.entityDevice(name, spec)
		topic := discovery.ConfigTopic(m.discoveryPrefix, name, spec, dev)
		previous := m.entityTopics[name]
		if announced[name] && previous.topic == topic {
			continue
		}
		if previous.topic != "" && previous.topic != topic && !previous.historic {
			// A delayed legacy anchor can restore an existing HA entity after
			// we provisionally announced this scoped sensor.
			if err := m.publish(ctx, previous.topic, true, ""); err != nil {
				return err
			}
			delete(m.pending, previous.topic)
			delete(m.history, previous.topic)
		}
		opts := discovery.EntityOptions{AvailabilityTopic: m.availabilityTopic, ExpireAfter: expiry}
		payload, err := discovery.MarshalConfig(discovery.BuildConfig(name, spec, dev, m.prefix+suffix, opts))
		if err != nil {
			return fmt.Errorf("mqtt: encode discovery %s: %w", name, err)
		}
		if err = m.publish(ctx, topic, true, payload); err != nil {
			return err
		}
		if m.entityTopics == nil {
			m.entityTopics = make(map[string]announcedTopic)
		}
		m.entityTopics[name] = announcedTopic{topic: topic, historic: dev.EntitySerial != ""}
		announced[name] = true
	}
	return nil
}

func (m *MQTTSink) publishAvailability(ctx context.Context) error {
	if !m.onlinePending {
		return nil
	}
	if err := m.publish(ctx, m.availabilityTopic, true, "online"); err != nil {
		return err
	}
	m.onlinePending = false
	return nil
}

const publishTimeout = 5 * time.Second

func (m *MQTTSink) publish(ctx context.Context, topic string, retain bool, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.client.IsConnectionOpen() {
		return fmt.Errorf("mqtt: disconnected publishing %s", topic)
	}
	timeout, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	token := m.client.Publish(topic, 1, retain, payload)
	select {
	case <-token.Done():
		if err := token.Error(); err != nil {
			return fmt.Errorf("mqtt: publish %s: %w", topic, err)
		}
		return nil
	case <-timeout.Done():
		return fmt.Errorf("mqtt: publish %s: %w", topic, timeout.Err())
	}
}
