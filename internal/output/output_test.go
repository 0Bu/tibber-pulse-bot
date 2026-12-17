package output

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
	"github.com/0Bu/tibber-pulse-bot/internal/pulse"
	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

func TestReadingState(t *testing.T) {
	got := readingState([]sml.Reading{
		{Name: "power_total", Value: 3.125},
		{Name: "meter_serial", Raw: "LGZ-81199038"},
		{OBIS: "1-0:96.50.1*1", Value: 7},
	})
	if got["power_total"] != 3.125 {
		t.Errorf("power_total = %v", got["power_total"])
	}
	if got["meter_serial"] != "LGZ-81199038" {
		t.Errorf("meter_serial = %v", got["meter_serial"])
	}
	unknown, ok := got["obis"].(map[string]any)
	if !ok || unknown["1-0:96.50.1*1"] != float64(7) {
		t.Errorf("obis = %#v", got["obis"])
	}
}

func TestEmptyOctetsRemainStrings(t *testing.T) {
	readings := []sml.Reading{
		{Name: "power_total", Unit: "W", EmptyOctets: true},
		{Name: "power_l1", Unit: "W", Value: 0},
		{Name: "power_l2", Unit: "W", Bool: ptr(false)},
		{OBIS: "1-0:96.50.2*6", EmptyOctets: true},
	}
	state := readingState(readings)
	if state["power_total"] != "" || state["power_l1"] != float64(0) || state["power_l2"] != false {
		t.Fatalf("MQTT scalar types: %#v", state)
	}
	if got := state["obis"].(map[string]any)["1-0:96.50.2*6"]; got != "" {
		t.Fatalf("unknown OBIS octets = %#v, want empty string", got)
	}
	var full, compact strings.Builder
	if err := NewStdoutSink(&full).Publish(t.Context(), readings); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full.String(), `1-0:96.50.2*6 = ""`) {
		t.Fatalf("empty octets in stdout: %s", full.String())
	}
	if err := NewCompactStdoutSink(&compact).Publish(t.Context(), readings); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(compact.String(), `P="" P1=0.000W P2=false`) {
		t.Fatalf("compact output: %s", compact.String())
	}
}

func TestDiagnosticStateIsReduced(t *testing.T) {
	var status pulse.Status
	status.WiFi.RSSI = ptr(-55)
	u := BridgeUpdate{
		Metrics: pulse.Metrics{
			BatteryVoltage: ptr(3.3), Temperature: ptr(21.5), AvgRSSI: ptr(-67.0),
			MeterCorruptCountRecv: ptr(2),
		},
		Node:   &pulse.Node{Available: ptr(true), LastDataMS: ptr(int64(2500))},
		Status: &status,
	}
	got := diagnosticState(u)
	wantKeys := []string{
		"bridge_available", "last_data_age", "meter_link_rssi", "wifi_rssi",
		"bridge_battery_voltage", "bridge_temperature", "corrupt_readings",
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("diagnostics has %d values, want %d: %#v", len(got), len(wantKeys), got)
	}
	for _, key := range wantKeys {
		if _, ok := got[key]; !ok {
			t.Errorf("missing diagnostic %q", key)
		}
		if _, ok := discovery.Diagnostics[key]; !ok {
			t.Errorf("diagnostic %q has no HA metadata", key)
		}
	}
	if got["last_data_age"] != 2.5 {
		t.Errorf("last_data_age = %v, want 2.5", got["last_data_age"])
	}
	for _, removed := range []string{"lqi", "uptime", "node_id", "wifi_ssid", "cloud_mqtt", "update_available"} {
		if _, ok := got[removed]; ok {
			t.Errorf("overloaded diagnostic %q is still present", removed)
		}
	}
}

func TestDiagnosticStateOmitsFailedOptionalEndpoints(t *testing.T) {
	got := diagnosticState(BridgeUpdate{Metrics: pulse.Metrics{BatteryVoltage: ptr(3.3)}})
	for _, key := range []string{"bridge_available", "last_data_age", "wifi_rssi"} {
		if _, ok := got[key]; ok {
			t.Errorf("%q should be absent without its endpoint", key)
		}
	}
}

func TestCompactStdoutFields(t *testing.T) {
	readings := []sml.Reading{
		{Name: "power_total", Value: 1, Unit: "W"},
		{Name: "power_l1", Value: 2, Unit: "W"},
		{Name: "power_l2", Value: 3, Unit: "W"},
		{Name: "power_l3", Value: 4, Unit: "W"},
		{Name: "energy_import_total", Value: 5, Unit: "Wh"},
		{Name: "energy_export_total", Value: 6, Unit: "Wh"},
		{Name: "voltage_l1", Value: 230, Unit: "V"},
		{Name: "voltage_l2", Value: 231, Unit: "V"},
		{Name: "voltage_l3", Value: 232, Unit: "V"},
		{Name: "current_l1", Value: 1.5, Unit: "A"},
		{Name: "current_l2", Value: 2.5, Unit: "A"},
		{Name: "current_l3", Value: 3.5, Unit: "A"},
		{Name: "frequency", Value: 50, Unit: "Hz"},
		{Name: "other", Value: 99, Unit: "W"},
	}

	var buf strings.Builder
	if err := NewCompactStdoutSink(&buf).Publish(context.Background(), readings); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	out := buf.String()
	wantLabels := []string{"P=", "P1=", "P2=", "P3=", "Eimp=", "Eexp=", "U1=", "U2=", "U3=", "I1=", "I2=", "I3=", "f="}
	pos := 0
	for _, label := range wantLabels {
		idx := strings.Index(out[pos:], label)
		if idx < 0 {
			t.Fatalf("missing %q after offset %d in %q", label, pos, out)
		}
		pos += idx + len(label)
	}
	if strings.Contains(out, "other=") {
		t.Errorf("unexpected unknown reading in %q", out)
	}
}

func ptr[T any](x T) *T { return &x }

type fakeToken struct{ err error }

func (t *fakeToken) Wait() bool                     { return true }
func (t *fakeToken) WaitTimeout(time.Duration) bool { return true }
func (t *fakeToken) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (t *fakeToken) Error() error { return t.err }

type publishedMessage struct {
	payload string
	retain  bool
}

type fakeMQTTClient struct {
	mu        sync.Mutex
	published map[string]publishedMessage
	subFunc   func(topic string, qos byte, callback mqtt.MessageHandler) mqtt.Token
}

func newFakeMQTTClient() *fakeMQTTClient {
	return &fakeMQTTClient{published: map[string]publishedMessage{}}
}

func (c *fakeMQTTClient) message(topic string) (publishedMessage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.published[topic]
	return p, ok
}

func (c *fakeMQTTClient) stateTopics(prefix string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var topics []string
	for topic := range c.published {
		if strings.HasPrefix(topic, prefix+"/") {
			topics = append(topics, topic)
		}
	}
	return topics
}

func (c *fakeMQTTClient) Publish(topic string, _ byte, retain bool, payload any) mqtt.Token {
	var raw string
	switch p := payload.(type) {
	case string:
		raw = p
	case []byte:
		raw = string(p)
	}
	c.mu.Lock()
	c.published[topic] = publishedMessage{payload: raw, retain: retain}
	c.mu.Unlock()
	return &fakeToken{}
}

func (c *fakeMQTTClient) Subscribe(topic string, qos byte, h mqtt.MessageHandler) mqtt.Token {
	if c.subFunc != nil {
		return c.subFunc(topic, qos, h)
	}
	return &fakeToken{}
}
func (c *fakeMQTTClient) Unsubscribe(...string) mqtt.Token { return &fakeToken{} }
func (c *fakeMQTTClient) Disconnect(uint)                  {}
func (c *fakeMQTTClient) IsConnected() bool                { return true }
func (c *fakeMQTTClient) IsConnectionOpen() bool           { return true }
func (c *fakeMQTTClient) Connect() mqtt.Token              { return &fakeToken{} }
func (c *fakeMQTTClient) SubscribeMultiple(map[string]byte, mqtt.MessageHandler) mqtt.Token {
	return &fakeToken{}
}
func (c *fakeMQTTClient) AddRoute(string, mqtt.MessageHandler)    {}
func (c *fakeMQTTClient) OptionsReader() mqtt.ClientOptionsReader { return mqtt.ClientOptionsReader{} }

func newTestMQTTSink(client *fakeMQTTClient, discoveryPrefix string) *MQTTSink {
	return &MQTTSink{
		client:                 client,
		prefix:                 "tibber/pulse",
		discoveryPrefix:        discoveryPrefix,
		availabilityTopic:      "tibber/pulse/status",
		readingsExpireAfter:    30,
		diagnosticsExpireAfter: 180,
		readingsDiscovered:     map[string]bool{},
		diagnosticsDiscovered:  map[string]bool{},

		diagnostics: map[string]any{},
		device:      discovery.Device{BridgeHost: "192.168.1.5"},
	}
}

func TestPublishUsesOneReadingsTopic(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "")
	err := m.Publish(context.Background(), []sml.Reading{
		{Name: "power_total", Value: 3},
		{Name: "energy_import_total", Value: 42},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	topics := client.stateTopics("tibber/pulse")
	if len(topics) != 1 || topics[0] != "tibber/pulse/readings" {
		t.Fatalf("state topics = %v, want only readings", topics)
	}
	msg, _ := client.message("tibber/pulse/readings")
	var state map[string]any
	if err := json.Unmarshal([]byte(msg.payload), &state); err != nil {
		t.Fatalf("readings JSON: %v", err)
	}
	if state["power_total"] != float64(3) || state["energy_import_total"] != float64(42) {
		t.Errorf("readings state = %#v", state)
	}
	if msg.retain {
		t.Error("readings state must not be retained")
	}
}

func TestPublishBridgeUpdateUsesOneDiagnosticsTopic(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "")
	if err := m.PublishBridgeUpdate(context.Background(), BridgeUpdate{Metrics: pulse.Metrics{BatteryVoltage: ptr(3.3)}}); err != nil {
		t.Fatalf("PublishBridgeUpdate: %v", err)
	}
	topics := client.stateTopics("tibber/pulse")
	if len(topics) != 1 || topics[0] != "tibber/pulse/diagnostics" {
		t.Fatalf("state topics = %v, want only diagnostics", topics)
	}
}

func TestDiscoveryGroupsReadingsAndDiagnosticsOnOneDevice(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	var status pulse.Status
	status.WiFi.RSSI = ptr(-55)
	if err := m.PublishBridgeUpdate(context.Background(), BridgeUpdate{
		Metrics: pulse.Metrics{BatteryVoltage: ptr(3.3), Temperature: ptr(21.0), AvgRSSI: ptr(-67.0)},
		Node:    &pulse.Node{Available: ptr(true), LastDataMS: ptr(int64(1000))},
		Status:  &status,
	}); err != nil {
		t.Fatalf("PublishBridgeUpdate: %v", err)
	}
	if err := m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-81199038"},
		{Name: "manufacturer", Raw: "LGZ"},
		{Name: "power_total", Value: 3},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	dev := discovery.Device{MeterSerial: "LGZ-81199038"}
	powerTopic := discovery.ConfigTopic("homeassistant", "power_total", discovery.Sensors["power_total"], dev)
	diagTopic := discovery.ConfigTopic("homeassistant", "bridge_available", discovery.Diagnostics["bridge_available"], dev)
	power := decodeConfig(t, client, powerTopic)
	diag := decodeConfig(t, client, diagTopic)
	if power["state_topic"] != "tibber/pulse/readings" {
		t.Errorf("power state_topic = %v", power["state_topic"])
	}
	if diag["state_topic"] != "tibber/pulse/diagnostics" {
		t.Errorf("diagnostic state_topic = %v", diag["state_topic"])
	}
	if diag["entity_category"] != "diagnostic" {
		t.Errorf("entity_category = %v", diag["entity_category"])
	}
	powerDev := power["device"].(map[string]any)
	diagDev := diag["device"].(map[string]any)
	if powerDev["name"] != diagDev["name"] || powerDev["name"] != "Tibber Pulse LGZ-81199038" {
		t.Errorf("devices differ: power=%v diagnostic=%v", powerDev["name"], diagDev["name"])
	}
	if _, ok := diagDev["via_device"]; ok {
		t.Error("diagnostics must not create or link to a separate bridge device")
	}
	stateTopics := client.stateTopics("tibber/pulse")
	if len(stateTopics) != 2 {
		t.Fatalf("state topics = %v, want readings + diagnostics", stateTopics)
	}
}

func decodeConfig(t *testing.T, client *fakeMQTTClient, topic string) map[string]any {
	t.Helper()
	msg, ok := client.message(topic)
	if !ok {
		t.Fatalf("missing discovery config %q", topic)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(msg.payload), &cfg); err != nil {
		t.Fatalf("decode %q: %v", topic, err)
	}
	if !msg.retain {
		t.Errorf("discovery config %q is not retained", topic)
	}
	return cfg
}

type fakeMQTTMessage struct {
	topic   string
	payload []byte
}

func (m *fakeMQTTMessage) Duplicate() bool   { return false }
func (m *fakeMQTTMessage) Qos() byte         { return 0 }
func (m *fakeMQTTMessage) Retained() bool    { return true }
func (m *fakeMQTTMessage) Topic() string     { return m.topic }
func (m *fakeMQTTMessage) MessageID() uint16 { return 0 }
func (m *fakeMQTTMessage) Payload() []byte   { return m.payload }
func (m *fakeMQTTMessage) Ack()              {}

func TestManufacturerHexDoesNotOverwriteASCII(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")

	// First telegram establishes meter_serial and manufacturer "LGZ" (ASCII)
	err := m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-12345678"},
		{Name: "manufacturer", Raw: "LGZ"},
		{Name: "power_total", Value: 100},
	})
	if err != nil {
		t.Fatalf("Publish 1: %v", err)
	}

	m.mu.Lock()
	mfg1 := m.device.Manufacturer
	m.mu.Unlock()
	if mfg1 != "LGZ" {
		t.Fatalf("expected manufacturer LGZ, got %q", mfg1)
	}

	// Second telegram attempts to overwrite with hex string "4c475a"
	err = m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-12345678"},
		{Name: "manufacturer", Raw: "4c475a"},
		{Name: "power_total", Value: 105},
	})
	if err != nil {
		t.Fatalf("Publish 2: %v", err)
	}

	m.mu.Lock()
	mfg2 := m.device.Manufacturer
	m.mu.Unlock()
	if mfg2 != "LGZ" {
		t.Errorf("hex string 4c475a overwrote ASCII manufacturer: got %q, want LGZ", mfg2)
	}
}

func TestManufacturerHexIgnoredWhenInitiallyEmpty(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")

	// First telegram contains hex string "4c475a"
	err := m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-12345678"},
		{Name: "manufacturer", Raw: "4c475a"},
		{Name: "power_total", Value: 100},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	m.mu.Lock()
	mfg := m.device.Manufacturer
	m.mu.Unlock()
	if mfg != "" {
		t.Errorf("expected manufacturer to remain empty when hex 4c475a received, got %q", mfg)
	}
}

func TestTOCTOUAtomicReservation(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	m.device.MeterSerial = "LGZ-9999"

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Publish(context.Background(), []sml.Reading{
				{Name: "meter_serial", Raw: "LGZ-9999"},
				{Name: "power_total", Value: 250},
			})
		}()
	}
	wg.Wait()

	// Verify discovery was announced cleanly
	m.mu.Lock()
	discovered := m.readingsDiscovered["power_total"]
	m.mu.Unlock()
	if !discovered {
		t.Error("power_total was not discovered")
	}
}

func TestReadingStatePreservesCleanManufacturer(t *testing.T) {
	clean := sml.Reading{Name: "manufacturer", Raw: "LGZ"}
	for _, invalid := range []sml.Reading{
		{Name: "manufacturer", Raw: "4c475a"},
		{Name: "manufacturer", Value: 7},
		{Name: "manufacturer", Bool: ptr(true)},
	} {
		for _, readings := range [][]sml.Reading{{clean, invalid}, {invalid, clean}} {
			if got := readingState(readings)["manufacturer"]; got != "LGZ" {
				t.Errorf("readings %v yielded manufacturer %v, want LGZ", readings, got)
			}
		}
		if got, ok := readingState([]sml.Reading{invalid})["manufacturer"]; ok {
			t.Errorf("invalid manufacturer %v published as %v", invalid, got)
		}
	}
}

func TestNonFNNMeterSerialFallback(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")

	// Meter without DIN 43863-5 FNN server-ID sends only server_id hex or device_id
	err := m.Publish(context.Background(), []sml.Reading{
		{Name: "server_id", Raw: "010203040506070809"},
		{Name: "power_total", Value: 200},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	m.mu.Lock()
	serial := m.device.MeterSerial
	m.mu.Unlock()
	if serial != "010203040506070809" {
		t.Errorf("expected MeterSerial to fall back to server_id, got %q", serial)
	}

	m.mu.Lock()
	discovered := m.readingsDiscovered["power_total"]
	m.mu.Unlock()
	if !discovered {
		t.Error("expected power_total discovery to succeed with fallback serial")
	}
}

func TestMeterSerialTransitionReannouncesDiscovery(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")

	// First telegram only has fallback serial (e.g. server_id)
	err := m.Publish(context.Background(), []sml.Reading{
		{Name: "server_id", Raw: "010203040506070809"},
		{Name: "power_total", Value: 100},
	})
	if err != nil {
		t.Fatalf("Publish 1: %v", err)
	}

	topicOld := powerConfig(rawKey("010203040506070809", ""))
	if _, ok := client.message(topicOld); !ok {
		t.Fatalf("expected discovery on %s", topicOld)
	}

	// Second telegram receives decoded meter_serial
	err = m.Publish(context.Background(), []sml.Reading{
		{Name: "server_id", Raw: "010203040506070809"},
		{Name: "meter_serial", Raw: "LGZ-81199038"},
		{Name: "power_total", Value: 150},
	})
	if err != nil {
		t.Fatalf("Publish 2: %v", err)
	}

	m.mu.Lock()
	serial := m.device.MeterSerial
	m.mu.Unlock()
	if serial != "LGZ-81199038" {
		t.Errorf("expected MeterSerial = LGZ-81199038, got %q", serial)
	}

	topicNew := "homeassistant/sensor/tibber_pulse_lgz_81199038_power_total/config"
	if _, ok := client.message(topicNew); !ok {
		t.Errorf("expected discovery re-announcement on %s after serial transition", topicNew)
	}
	msgOld, ok := client.message(topicOld)
	if !ok || msgOld.payload != "" || !msgOld.retain {
		t.Errorf("expected previous discovery topic %s to be retracted with empty retained payload, got %#v (published=%v)", topicOld, msgOld, ok)
	}
}

func TestSetBridgeHostSanitization(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")

	cases := []struct {
		input string
		want  string
	}{
		{"192.168.1.100", "192.168.1.100"},
		{"http://192.168.1.100/", "192.168.1.100"},
		{"https://bridge.local:8080/", "bridge.local:8080"},
		{"  ws://10.0.0.1/  ", "10.0.0.1"},
	}

	for _, tc := range cases {
		m.SetBridgeHost(tc.input)
		m.mu.Lock()
		got := m.device.BridgeHost
		m.mu.Unlock()
		if got != tc.want {
			t.Errorf("SetBridgeHost(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestDiscoveryIncludesAvailabilityAndExpiration(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	if err := m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-81199038"},
		{Name: "power_total", Value: 100},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dev := discovery.Device{MeterSerial: "LGZ-81199038"}
	powerTopic := discovery.ConfigTopic("homeassistant", "power_total", discovery.Sensors["power_total"], dev)
	power := decodeConfig(t, client, powerTopic)

	if power["availability_topic"] != "tibber/pulse/status" {
		t.Errorf("availability_topic = %v, want tibber/pulse/status", power["availability_topic"])
	}
	if power["payload_available"] != "online" {
		t.Errorf("payload_available = %v, want online", power["payload_available"])
	}
	if power["payload_not_available"] != "offline" {
		t.Errorf("payload_not_available = %v, want offline", power["payload_not_available"])
	}
	if power["expire_after"] != float64(30) {
		t.Errorf("expire_after = %v, want 30", power["expire_after"])
	}

	if err := m.PublishBridgeUpdate(context.Background(), BridgeUpdate{
		Metrics: pulse.Metrics{BatteryVoltage: ptr(3.0)},
		Node:    &pulse.Node{Available: ptr(true)},
	}); err != nil {
		t.Fatalf("PublishBridgeUpdate: %v", err)
	}
	diagTopic := discovery.ConfigTopic("homeassistant", "bridge_available", discovery.Diagnostics["bridge_available"], dev)
	diag := decodeConfig(t, client, diagTopic)

	if diag["availability_topic"] != "tibber/pulse/status" {
		t.Errorf("diag availability_topic = %v, want tibber/pulse/status", diag["availability_topic"])
	}
	if diag["expire_after"] != float64(180) {
		t.Errorf("diag expire_after = %v, want 180", diag["expire_after"])
	}
}

func TestMQTTSinkClosePublishesOffline(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	m.Close()

	msg, ok := client.message("tibber/pulse/status")
	if !ok {
		t.Fatal("expected status topic to be published on Close")
	}
	if msg.payload != "offline" {
		t.Errorf("payload = %q, want 'offline'", msg.payload)
	}
	if !msg.retain {
		t.Error("expected status message to be retained")
	}
}

// brokerPublish is one PUBLISH packet received by the in-process test broker.
type brokerPublish struct {
	topic   string
	payload string
	retain  bool
}

// startTestBroker accepts one MQTT 3.1.1 client and answers just enough of the
// protocol for paho to connect, publish and subscribe; every SUBSCRIBE is
// answered with subackCode. QoS 1 publishes get a PUBACK, QoS 2 is unsupported.
func startTestBroker(t *testing.T, subackCode byte) (port int, pubs <-chan brokerPublish) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan brokerPublish, 16)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		for {
			hdr, err := r.ReadByte()
			if err != nil {
				return
			}
			var n, shift int
			for {
				b, err := r.ReadByte()
				if err != nil {
					return
				}
				n |= int(b&0x7f) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
			}
			body := make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			switch hdr >> 4 {
			case 1: // CONNECT
				_, _ = conn.Write([]byte{0x20, 0x02, 0x00, 0x00})
			case 3: // PUBLISH
				tl := int(body[0])<<8 | int(body[1])
				topic, rest := string(body[2:2+tl]), body[2+tl:]
				if qos := hdr >> 1 & 0x03; qos > 0 {
					_, _ = conn.Write([]byte{0x40, 0x02, rest[0], rest[1]})
					rest = rest[2:]
				}
				select {
				case ch <- brokerPublish{topic: topic, payload: string(rest), retain: hdr&0x01 != 0}:
				default: // a test that does not read publishes must not stall the broker
				}
			case 8: // SUBSCRIBE: one filter per request is all the sink sends
				_, _ = conn.Write([]byte{0x90, 0x03, body[0], body[1], subackCode})
			case 10: // UNSUBSCRIBE
				_, _ = conn.Write([]byte{0xb0, 0x02, body[0], body[1]})
			case 12: // PINGREQ
				_, _ = conn.Write([]byte{0xd0, 0x00})
			case 14: // DISCONNECT
				return
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, ch
}

func TestNewMQTTSinkPublishesOnlineOnConnect(t *testing.T) {
	port, pubs := startTestBroker(t, 0x00)
	m, err := NewMQTTSink("127.0.0.1", port, "test-client", "tibber/pulse", "", 30, 180)
	if err != nil {
		t.Fatalf("NewMQTTSink: %v", err)
	}
	defer m.Close()

	select {
	case p := <-pubs:
		if p.topic != "tibber/pulse/status" || p.payload != "online" || !p.retain {
			t.Fatalf("first publish = %+v, want retained online on tibber/pulse/status", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no availability publish after connect")
	}
}

func TestRefusedSubscriptionStillPublishesDiagnostics(t *testing.T) {
	port, _ := startTestBroker(t, 0x80)
	m, err := NewMQTTSink("127.0.0.1", port, "test-client", "tibber/pulse", "homeassistant", 30, 180)
	if err != nil {
		t.Fatalf("NewMQTTSink: %v", err)
	}
	defer m.Close()

	m.SetBridgeHost("bridge.local")
	if err := m.PublishBridgeUpdate(context.Background(), BridgeUpdate{}); err != nil {
		t.Fatal("diagnostics must still publish when read-only discovery sweep is denied:", err)
	}
}

func TestSetExpireAfterReannounces(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	readings := []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-81199038"},
		{Name: "power_total", Value: 100},
	}
	if err := m.Publish(context.Background(), readings); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := m.PublishBridgeUpdate(context.Background(), BridgeUpdate{Metrics: pulse.Metrics{BatteryVoltage: ptr(3.0)}}); err != nil {
		t.Fatalf("PublishBridgeUpdate: %v", err)
	}
	m.SetExpireAfter(360, 360)
	if err := m.Publish(context.Background(), readings); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dev := discovery.Device{MeterSerial: "LGZ-81199038"}
	powerTopic := discovery.ConfigTopic("homeassistant", "power_total", discovery.Sensors["power_total"], dev)
	if got := decodeConfig(t, client, powerTopic)["expire_after"]; got != float64(360) {
		t.Errorf("readings expire_after after fallback = %v, want 360", got)
	}
	diagTopic := discovery.ConfigTopic("homeassistant", "bridge_battery_voltage", discovery.Diagnostics["bridge_battery_voltage"], dev)
	if got := decodeConfig(t, client, diagTopic)["expire_after"]; got != float64(360) {
		t.Errorf("diagnostics expire_after after fallback = %v, want 360", got)
	}

	// The re-announce must not forget which configs to retract on a serial change.
	if err := m.Publish(context.Background(), []sml.Reading{
		{Name: "meter_serial", Raw: "EMH-1"},
		{Name: "power_total", Value: 100},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if msg, ok := client.message(powerTopic); !ok || msg.payload != "" {
		t.Errorf("old-serial config %s not retracted after SetExpireAfter: %+v", powerTopic, msg)
	}
}

func TestRetainedCleanupAfterRestartAndLateReplay(t *testing.T) {
	client := newFakeMQTTClient()
	m := newTestMQTTSink(client, "homeassistant")
	m.SetBridgeHost("pulse")
	var deliver mqtt.MessageHandler
	client.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token { deliver = h; return &fakeToken{} }
	publish := func() {
		t.Helper()
		if err := m.Publish(context.Background(), []sml.Reading{{Name: "meter_serial", Raw: "LGZ-2"}, {Name: "power_total", Value: 9}}); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	if deliver == nil {
		t.Fatal("no retained discovery subscription")
	}
	oldDev := discovery.Device{MeterSerial: "LGZ-1"}
	spec := discovery.Sensors["power_total"]
	oldTopic := discovery.ConfigTopic("homeassistant", "power_total", spec, oldDev)
	config, _ := discovery.MarshalConfig(discovery.BuildConfig("power_total", spec, oldDev, "tibber/pulse/readings"))
	deliver(client, &fakeMQTTMessage{topic: oldTopic, payload: config})
	legacy := func(host, name string) string {
		dev := discovery.LegacyBridgeDevice{Host: host}
		topic := discovery.LegacyBridgeConfigTopic("homeassistant", name, "sensor", dev)
		cfg, _ := json.Marshal(map[string]any{"unique_id": dev.Identifier() + "_" + name, "state_topic": "tibber/pulse/bridge/" + name, "device": map[string]any{"identifiers": []string{dev.Identifier()}}})
		deliver(client, &fakeMQTTMessage{topic: topic, payload: cfg})
		return topic
	}
	own := legacy("pulse", "rssi")
	foreign := legacy("pulse-garage", "rssi")
	publish()
	for _, topic := range []string{oldTopic, own} {
		if msg, ok := client.message(topic); !ok || !msg.retain || msg.payload != "" {
			t.Errorf("%s missing retained tombstone", topic)
		}
	}
	if _, ok := client.message(foreign); ok {
		t.Errorf("deleted another bridge's config on %s", foreign)
	}
}

type failTombstone struct {
	*fakeMQTTClient
	fail bool
}

func (c *failTombstone) Publish(topic string, qos byte, retain bool, payload any) mqtt.Token {
	if s, ok := payload.(string); ok && s == "" && c.fail {
		c.fail = false
		return &fakeToken{err: io.ErrClosedPipe}
	}
	return c.fakeMQTTClient.Publish(topic, qos, retain, payload)
}
func TestMeterHandoverRetriesUnacknowledgedRetraction(t *testing.T) {
	c := &failTombstone{fakeMQTTClient: newFakeMQTTClient()}
	m := newTestMQTTSink(c.fakeMQTTClient, "homeassistant")
	m.client = c
	publish := func(id string) error {
		return m.Publish(context.Background(), []sml.Reading{{Name: "server_id", Raw: id}, {Name: "power_total", Value: 1}})
	}
	if err := publish("aaa"); err != nil {
		t.Fatal(err)
	}
	c.fail = true
	if err := publish("bbb"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected tombstone failure, got %v", err)
	}
	if err := publish("bbb"); err != nil {
		t.Fatal(err)
	}
	if m.device.MeterSerial != "bbb" {
		t.Fatalf("replacement non-FNN meter tracked as %q", m.device.MeterSerial)
	}
	topic := powerConfig(rawKey("aaa", ""))
	if msg, ok := c.message(topic); !ok || msg.payload != "" || !msg.retain {
		t.Fatal("old config not retracted")
	}
	if msg, _ := c.message("tibber/pulse/readings"); !strings.Contains(msg.payload, rawKey("bbb", "")) {
		t.Fatalf("missing fallback identity on state: %s", msg.payload)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func TestStdoutErrorAndBoolean(t *testing.T) {
	readings := []sml.Reading{{OBIS: "unknown", Bool: ptr(false)}}
	if err := NewStdoutSink(failingWriter{}).Publish(context.Background(), readings); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := NewStdoutSink(&b).Publish(context.Background(), readings); err != nil || !strings.Contains(b.String(), "false") {
		t.Fatalf("output %q, err %v", b.String(), err)
	}
	if v := readingState(readings)["obis"].(map[string]any)["unknown"]; v != false {
		t.Fatalf("MQTT boolean = %#v", v)
	}
}

type pausedDiagnostic struct {
	*fakeMQTTClient
	started, resume chan struct{}
	oldConfig       string
}

func (c *pausedDiagnostic) Publish(topic string, qos byte, retain bool, payload any) mqtt.Token {
	if _, config := payload.([]byte); config && topic == c.oldConfig {
		close(c.started)
		<-c.resume
	}
	return c.fakeMQTTClient.Publish(topic, qos, retain, payload)
}
func TestMeterHandoverWaitsForDiagnosticPublish(t *testing.T) {
	topic := "homeassistant/sensor/tibber_pulse_old_01_wifi_rssi/config"
	c := &pausedDiagnostic{newFakeMQTTClient(), make(chan struct{}), make(chan struct{}), topic}
	m := newTestMQTTSink(c.fakeMQTTClient, "homeassistant")
	m.client = c
	publish := func(id string) error {
		return m.Publish(context.Background(), []sml.Reading{{Name: "meter_serial", Raw: id}, {Name: "power_total", Value: 1}})
	}
	if err := publish("OLD-01"); err != nil {
		t.Fatal(err)
	}
	var status pulse.Status
	status.WiFi.RSSI = ptr(-75)
	done := make(chan error, 2)
	go func() { done <- m.PublishBridgeUpdate(context.Background(), BridgeUpdate{Status: &status}) }()
	<-c.started
	go func() { done <- publish("NEW-02") }()
	close(c.resume)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if msg, ok := c.message(topic); !ok || !msg.retain || msg.payload != "" {
		t.Fatal("old diagnostic was resurrected")
	}
}
func TestSplitTelegramIdentityAliases(t *testing.T) {
	m := newTestMQTTSink(newFakeMQTTClient(), "homeassistant")
	for _, readings := range [][]sml.Reading{
		{{Name: "meter_serial", Raw: "LGZ-1"}, {Name: "server_id", Raw: "aabb"}},
		{{Name: "device_id", Raw: "0101"}},
		{{Name: "server_id", Raw: "aabb"}},
	} {
		if err := m.Publish(context.Background(), readings); err != nil {
			t.Fatal(err)
		}
		if m.device.MeterSerial != "LGZ-1" {
			t.Fatalf("split telegram changed identity to %s", m.device.MeterSerial)
		}
	}
}

func publishedState(t *testing.T, client *fakeMQTTClient, topic string) map[string]any {
	t.Helper()
	msg, ok := client.message(topic)
	if !ok {
		t.Fatalf("no publication on %s", topic)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(msg.payload), &state); err != nil {
		t.Fatalf("invalid state on %s: %v", topic, err)
	}
	return state
}

func TestMeterHandoverRetriesBeforeAnonymousReadings(t *testing.T) {
	client := &failTombstone{fakeMQTTClient: newFakeMQTTClient()}
	m := newTestMQTTSink(client.fakeMQTTClient, "homeassistant")
	m.client = client
	ctx := context.Background()
	if err := m.Publish(ctx, []sml.Reading{{Name: "server_id", Raw: "0101"}, {Name: "energy_import_total", Value: 400}}); err != nil {
		t.Fatal(err)
	}
	client.fail = true
	if err := m.Publish(ctx, []sml.Reading{{Name: "server_id", Raw: "0202"}, {Name: "energy_import_total", Value: 10}}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected tombstone failure, got %v", err)
	}
	if err := m.Publish(ctx, []sml.Reading{{Name: "energy_import_total", Value: 11}}); err != nil {
		t.Fatal(err)
	}
	state := publishedState(t, client.fakeMQTTClient, "tibber/pulse/readings")
	if state["meter_serial"] != rawKey("0202", "") || state["energy_import_total"] != float64(11) {
		t.Errorf("anonymous replacement reading attributed incorrectly: %v", state)
	}
	oldTopic := discovery.ConfigTopic("homeassistant", "energy_import_total", discovery.Sensors["energy_import_total"], discovery.Device{RegistryID: rawKey("0101", "")})
	if msg, ok := client.message(oldTopic); !ok || !msg.retain || msg.payload != "" {
		t.Errorf("old config was not retracted: %#v", msg)
	}
}

func TestUnlinkedMeterIDs(t *testing.T) {
	for _, tc := range []struct{ first, other string }{{"server_id", "device_id"}, {"device_id", "server_id"}} {
		t.Run(tc.first+" to "+tc.other, func(t *testing.T) {
			client := newFakeMQTTClient()
			m := newTestMQTTSink(client, "homeassistant")
			ctx := context.Background()
			publish := func(value float64, ids ...sml.Reading) map[string]any {
				t.Helper()
				if err := m.Publish(ctx, append(ids, sml.Reading{Name: "energy_import_total", Value: value})); err != nil {
					t.Fatal(err)
				}
				state := publishedState(t, client, "tibber/pulse/readings")
				if state["energy_import_total"] != value {
					t.Fatalf("raw reading missing: %v", state)
				}
				return state
			}
			singleKey, pairKey := rawKey("0101", ""), rawKey("0101", "0202")
			if tc.first == "device_id" {
				singleKey, pairKey = rawKey("", "0101"), rawKey("0202", "0101")
			}
			first := sml.Reading{Name: tc.first, Raw: "0101"}
			other := sml.Reading{Name: tc.other, Raw: "0202"}
			if state := publish(400, first); state["meter_serial"] != singleKey {
				t.Fatal(state)
			}
			for _, ids := range [][]sml.Reading{{other}, {other}, nil} {
				if state := publish(11, ids...); state["meter_serial"] != nil {
					t.Fatalf("unverified reading attributed to %v", state)
				}
			}
			if err := m.PublishBridgeUpdate(ctx, BridgeUpdate{Metrics: pulse.Metrics{BatteryVoltage: ptr(3.0)}}); err != nil {
				t.Fatal(err)
			}
			diagnostics := publishedState(t, client, "tibber/pulse/diagnostics")
			if diagnostics["meter_serial"] != nil || diagnostics["bridge_battery_voltage"] != 3.0 {
				t.Fatalf("unverified diagnostics: %v", diagnostics)
			}
			// A co-observed known ID verifies the second ID as an alias.
			if state := publish(401, first, other); state["meter_serial"] != pairKey {
				t.Fatal(state)
			}
			if state := publish(402, other); state["meter_serial"] != pairKey {
				t.Fatalf("verified alias lost: %v", state)
			}
		})
	}
}

func TestConflictingMeterIDAliases(t *testing.T) {
	m := newTestMQTTSink(newFakeMQTTClient(), "homeassistant")
	m.observeMeter(map[string]any{"meter_serial": "LGZ-1", "server_id": "0101", "device_id": "0202"})
	for _, observation := range []map[string]any{
		{"server_id": "0303", "device_id": "0202"},
		{"server_id": "0101", "device_id": "0404"},
	} {
		m.observeMeter(observation)
		if !m.identityUncertain || m.device.MeterSerial != "LGZ-1" || m.serverID != "0101" || m.deviceID != "0202" {
			t.Fatalf("conflicting IDs accepted: %+v", observation)
		}
	}
	m.observeMeter(map[string]any{"server_id": "0101", "device_id": "0202"})
	if m.identityUncertain || m.device.MeterSerial != "LGZ-1" {
		t.Fatal("confirmed IDs did not restore association")
	}
}

func TestLongRawIDsKeepMigratedEntityAfterReplay(t *testing.T) {
	server, device := strings.Repeat("ab", 17), strings.Repeat("cd", 22)
	config := historicRawConfig(t, "power_total", device, server, device)
	for generation := range 3 {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		replayConfigs(c, config)
		if id := publishMeterIDs(t, m, c, server, device); id != rawKey(server, device) {
			t.Fatalf("generation %d: unexpected state guard %v", generation, id)
		}
		config = retainedPower(t, c, device)
		if !strings.Contains(string(config.payload), rawKey(server, device)) {
			t.Fatalf("generation %d: legacy config missing scoped guard", generation)
		}
	}
}

func TestCompleteRawPairsSharingOneID(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	for _, pair := range []meterIDs{{"0101", "0202"}, {"0101", "0303"}, {"0404", "0303"}, {"0101", "0202"}} {
		want := rawKey(pair.serverID, pair.deviceID)
		if got := publishMeterIDs(t, m, c, pair.serverID, pair.deviceID); got != want {
			t.Fatalf("complete pair %+v published as %v, want %s", pair, got, want)
		}
		retainedPower(t, c, want)
	}
}
