package output

import (
	"bytes"
	"testing"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type liveConfigMessage struct{ *fakeMQTTMessage }

func (liveConfigMessage) Retained() bool { return false }

func TestRetainedInventoryReflectsBrokerSession(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	var handler mqtt.MessageHandler
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		handler = h
		return &fakeToken{}
	}
	old := legacyMeterConfig(t, "0101")
	other := legacyMeterConfig(t, "0202")
	if err := m.prepareDiscovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectHistory := func(config *fakeMQTTMessage, want bool) {
		t.Helper()
		m.collectRetained()
		_, known := m.history[config.topic]
		_, pending := m.pending[config.topic]
		if known != want || pending != want {
			t.Fatalf("%s known=%t pending=%t, want %t", config.topic, known, pending, want)
		}
	}
	handler(c, liveConfigMessage{old})
	expectHistory(old, false)
	handler(c, old)
	expectHistory(old, true)
	handler(c, liveConfigMessage{&fakeMQTTMessage{topic: old.topic}})
	expectHistory(old, false)

	handler(c, liveConfigMessage{old})
	expectHistory(old, true)
	foreign := &fakeMQTTMessage{topic: old.topic, payload: bytes.ReplaceAll(old.payload,
		[]byte("tibber/pulse/readings"), []byte("other/readings"))}
	handler(c, liveConfigMessage{foreign})
	expectHistory(old, false)

	handler(c, liveConfigMessage{old})
	expectHistory(old, true)
	previous := handler
	m.subscribed = false
	if err := m.prepareDiscovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	handler(c, other)
	previous(c, old)
	expectHistory(old, false)
	expectHistory(other, true)
}
