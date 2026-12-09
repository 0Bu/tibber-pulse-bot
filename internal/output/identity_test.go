package output

import (
	"context"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/0Bu/tibber-pulse-bot/internal/discovery"
	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

func publishMeterIDs(t *testing.T, m *MQTTSink, c *fakeMQTTClient, server, device string) any {
	t.Helper()
	readings := []sml.Reading{{Name: "power_total", Value: 9}}
	if server != "" {
		readings = append(readings, sml.Reading{Name: "server_id", Raw: server})
	}
	if device != "" {
		readings = append(readings, sml.Reading{Name: "device_id", Raw: device})
	}
	if err := m.Publish(t.Context(), readings); err != nil {
		t.Fatal(err)
	}
	return publishedState(t, c, "tibber/pulse/readings")["meter_serial"]
}

func powerConfig(serial string) string {
	return discovery.ConfigTopic("homeassistant", "power_total", discovery.Sensors["power_total"], discovery.Device{MeterSerial: serial})
}

// A config produced by 1.0.52 records only the serial used for its HA entity.
func legacyMeterConfig(t *testing.T, serial string) *fakeMQTTMessage {
	t.Helper()
	dev := discovery.Device{MeterSerial: serial, BridgeHost: "192.168.1.5"}
	cfg := discovery.BuildConfig("power_total", discovery.Sensors["power_total"], dev, "tibber/pulse/readings")
	payload, err := discovery.MarshalConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeMQTTMessage{topic: powerConfig(serial), payload: payload}
}

func retainedPower(t *testing.T, c *fakeMQTTClient, serial string) *fakeMQTTMessage {
	t.Helper()
	topic := powerConfig(serial)
	msg, ok := c.message(topic)
	if !ok || !msg.retain || msg.payload == "" {
		t.Fatalf("missing retained entity %s", topic)
	}
	return &fakeMQTTMessage{topic: topic, payload: []byte(msg.payload)}
}

func replayConfigs(c *fakeMQTTClient, configs ...*fakeMQTTMessage) {
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		for _, msg := range configs {
			h(c, msg)
		}
		return &fakeToken{}
	}
}

func TestColdRestartWaitsForHistoricMeterIdentity(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	m.initialReplayWait = time.Second
	old := legacyMeterConfig(t, "0202")
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		// Brokers may send SUBACK before delivering the retained payload.
		time.AfterFunc(5*time.Millisecond, func() { h(c, old) })
		return &fakeToken{}
	}
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != "0202" {
		t.Fatalf("first reading identified as %v", id)
	}
	if _, ok := c.message(powerConfig("0101")); ok {
		t.Fatal("created a second entity before replay")
	}
	prior := retainedPower(t, c, "0202")
	// The upgraded configuration now links the typed server ID to the same
	// HA identity, even when the first telegram no longer has the device ID.
	c = newFakeMQTTClient()
	m = newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, prior)
	if id := publishMeterIDs(t, m, c, "0101", ""); id != "0202" {
		t.Fatalf("verified alias lost across restart: %v", id)
	}
}

func TestLateReplayAndLateAliasConfirmation(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	old := legacyMeterConfig(t, "0202")
	var deliver mqtt.MessageHandler
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token { deliver = h; return &fakeToken{} }
	if id := publishMeterIDs(t, m, c, "0101", ""); id != "0101" {
		t.Fatal(id)
	}
	deliver(c, old)
	if id := publishMeterIDs(t, m, c, "0101", ""); id != "0101" {
		t.Fatal("unrelated prior raw ID blocked fresh data", id)
	}
	if msg, ok := c.message(old.topic); ok && msg.payload == "" {
		t.Fatal("deleted potential alias before receiving proof")
	}
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != "0202" {
		t.Fatal("late evidence did not recover existing entity", id)
	}
	retainedPower(t, c, "0202")
}

func TestCompetingHistoricalPairsRequireAnotherID(t *testing.T) {
	var history []*fakeMQTTMessage
	for _, server := range []string{"0101", "0303"} {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		if server == "0101" {
			publishMeterIDs(t, m, c, "", "0202")
		}
		id := publishMeterIDs(t, m, c, server, "0202").(string)
		history = append(history, retainedPower(t, c, id))
	}
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, history...)
	if id := publishMeterIDs(t, m, c, "", "0202"); id != nil {
		t.Fatalf("attributed ambiguous shared alias to %v", id)
	}
	for _, msg := range history {
		if _, ok := c.message(msg.topic); ok {
			t.Fatal("changed retained entry before confirming identity", msg.topic)
		}
	}
	if id := publishMeterIDs(t, m, c, "0303", "0202"); id != "0303" {
		t.Fatal("failed to distinguish confirmed pair", id)
	}
}

func TestDifferentMetersSharingRawLiteral(t *testing.T) {
	first := newFakeMQTTClient()
	m := newTestMQTTSink(first, "homeassistant")
	publishMeterIDs(t, m, first, "", "0202")
	publishMeterIDs(t, m, first, "0101", "0202")
	history := retainedPower(t, first, "0202")
	if id := publishMeterIDs(t, m, first, "0202", "0303"); id != "0303" {
		t.Fatalf("live replacement reused %v", id)
	}
	c := newFakeMQTTClient()
	m = newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, history)
	if id := publishMeterIDs(t, m, c, "0202", "0303"); id != "0303" {
		t.Fatalf("replacement reused registered key after restart: %v", id)
	}
	if msg, ok := c.message(history.topic); !ok || !msg.retain || msg.payload != "" {
		t.Errorf("different physical meter's config was not retracted: %#v", msg)
	}
}

func TestRawDiscoveryWithoutSubscription(t *testing.T) {
	port, _ := startTestBroker(t, 0x80)
	m, err := NewMQTTSink("127.0.0.1", port, "raw-no-read", "tibber/pulse", "homeassistant", 30, 180)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	m.SetBridgeHost("pulse")
	err = m.Publish(context.Background(), []sml.Reading{{Name: "server_id", Raw: "0101"}, {Name: "device_id", Raw: "0202"}, {Name: "power_total", Value: 1}})
	if err != nil || m.device.MeterSerial != "0101" {
		t.Fatalf("publish-only discovery: %s (%v)", m.device.MeterSerial, err)
	}
}

func legacySensorConfig(t *testing.T, serial, name, bridgeHost string) *fakeMQTTMessage {
	t.Helper()
	spec := discovery.Sensors[name]
	dev := discovery.Device{MeterSerial: serial, BridgeHost: bridgeHost}
	cfg := discovery.BuildConfig(name, spec, dev, "tibber/pulse/readings")
	payload, err := discovery.MarshalConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeMQTTMessage{
		topic:   discovery.ConfigTopic("homeassistant", name, spec, dev),
		payload: payload,
	}
}

func TestRestoreIdentityTieBreakDeterministic(t *testing.T) {
	c1 := newFakeMQTTClient()
	m1 := newTestMQTTSink(c1, "homeassistant")
	publishMeterIDs(t, m1, c1, "0101", "0202")
	histServer := retainedPower(t, c1, "0101")

	c2 := newFakeMQTTClient()
	m2 := newTestMQTTSink(c2, "homeassistant")
	publishMeterIDs(t, m2, c2, "", "0202")
	publishMeterIDs(t, m2, c2, "0101", "0202")
	histDevice := retainedPower(t, c2, "0202")

	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, histServer, histDevice)
	if id := publishMeterIDs(t, m, c, "", "0202"); id != "0101" {
		t.Fatalf("first publish selected %v, want 0101", id)
	}
	c.mu.Lock()
	delete(c.published, powerConfig("0101"))
	c.mu.Unlock()
	for i := range 20 {
		if id := publishMeterIDs(t, m, c, "", "0202"); id != "0101" {
			t.Fatalf("publish %d flapped to %v", i, id)
		}
		if _, ok := c.message(powerConfig("0101")); ok {
			t.Fatalf("publish %d re-announced discovery config", i)
		}
	}
}

func TestCompetingHistoricalPairsAsyncReplay(t *testing.T) {
	var history []*fakeMQTTMessage
	for _, server := range []string{"0101", "0303"} {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		if server == "0101" {
			publishMeterIDs(t, m, c, "", "0202")
		}
		id := publishMeterIDs(t, m, c, server, "0202").(string)
		history = append(history, retainedPower(t, c, id))
	}
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	m.initialReplayWait = time.Second
	m.replaySettleWait = 50 * time.Millisecond
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		time.AfterFunc(5*time.Millisecond, func() { h(c, history[0]) })
		time.AfterFunc(15*time.Millisecond, func() { h(c, history[1]) })
		return &fakeToken{}
	}
	if id := publishMeterIDs(t, m, c, "", "0202"); id != nil {
		t.Fatalf("attributed ambiguous async replay to %v", id)
	}
	for _, msg := range history {
		if _, ok := c.message(msg.topic); ok {
			t.Fatal("changed retained entry before confirming identity", msg.topic)
		}
	}
	if id := publishMeterIDs(t, m, c, "0303", "0202"); id != "0303" {
		t.Fatal("failed to distinguish confirmed pair", id)
	}
}

func TestBlockedSerialDoesNotMaskValidCandidate(t *testing.T) {
	c0 := newFakeMQTTClient()
	m0 := newTestMQTTSink(c0, "homeassistant")
	publishMeterIDs(t, m0, c0, "0101", "9999")
	conflicting := retainedPower(t, c0, "0101")
	legacy0101 := legacySensorConfig(t, "0101", "energy_import_total", "192.168.1.5")
	legacy0202 := legacyMeterConfig(t, "0202")

	for range 10 {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		replayConfigs(c, conflicting, legacy0101, legacy0202)
		if id := publishMeterIDs(t, m, c, "0101", "0202"); id != "0202" {
			t.Fatalf("expected unblocked candidate 0202, got %v", id)
		}
	}
}

func TestLiveHandoverClearsRetractedHistory(t *testing.T) {
	c0 := newFakeMQTTClient()
	m0 := newTestMQTTSink(c0, "homeassistant")
	publishMeterIDs(t, m0, c0, "0101", "0202")
	histA := retainedPower(t, c0, "0101")

	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, histA)
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != "0101" {
		t.Fatalf("initial meter: %v", id)
	}
	if id := publishMeterIDs(t, m, c, "0303", "0404"); id != "0303" {
		t.Fatalf("second meter: %v", id)
	}
	if msg, ok := c.message(histA.topic); !ok || !msg.retain || msg.payload != "" {
		t.Fatalf("first meter config not retracted: %#v", msg)
	}
	if _, ok := m.history[histA.topic]; ok {
		t.Fatal("retracted config remained in m.history")
	}
	if id := publishMeterIDs(t, m, c, "0505", "0202"); id != "0505" {
		t.Fatalf("third meter resurrected retired history: %v", id)
	}
}

func TestSameMeterRefreshesAfterBridgeHostChange(t *testing.T) {
	own := legacySensorConfig(t, "LGZ-1", "energy_import_total", "192.168.1.5")
	other := legacyMeterConfig(t, "LGZ-2")
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	m.SetBridgeHost("192.168.1.6")
	replayConfigs(c, own, other)

	err := m.Publish(t.Context(), []sml.Reading{
		{Name: "meter_serial", Raw: "LGZ-1"},
		{Name: "power_total", Value: 9},
	})
	if err != nil {
		t.Fatal(err)
	}
	refreshed, ok := c.message(own.topic)
	if !ok || !strings.Contains(refreshed.payload, "http://192.168.1.6/") {
		t.Fatalf("active meter config not refreshed with new bridge host: %#v", refreshed)
	}
	if _, ok := c.message(other.topic); ok {
		t.Fatalf("unrelated bridge config %s was modified", other.topic)
	}
}
