package output

import (
	"context"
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
