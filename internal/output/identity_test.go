package output

import (
	"context"
	"encoding/json"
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
	return publishedState(t, c, m.prefix+"/readings")["meter_serial"]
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

func rawKey(server, device string) string {
	return discovery.RawIdentifier("tibber/pulse", server, device)
}

// 1.0.53 and 1.0.54 used a global serial and an additional typed identifier.
func historicRawConfig(t *testing.T, name, serial, server, device string) *fakeMQTTMessage {
	t.Helper()
	return historicRawConfigForSource(t, "tibber/pulse", "192.168.1.5", name, serial, server, device)
}

// Construct the 1.0.54 wire payload independently of the current config builder.
func historicRawConfigForSource(t *testing.T, prefix, host, name, serial, server, device string) *fakeMQTTMessage {
	t.Helper()
	uniqueID := "tibber_pulse_" + serial + "_" + name
	payload, err := json.Marshal(map[string]any{
		"unique_id":   uniqueID,
		"state_topic": prefix + "/readings",
		"device": map[string]any{
			"identifiers":       []string{serial, "tibber-pulse-ids:" + server + ":" + device},
			"configuration_url": "http://" + host + "/",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fakeMQTTMessage{topic: "homeassistant/sensor/" + uniqueID + "/config", payload: payload}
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
	old := historicRawConfig(t, "power_total", "0202", "0101", "0202")
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		// Brokers may send SUBACK before delivering the retained payload.
		time.AfterFunc(5*time.Millisecond, func() { h(c, old) })
		return &fakeToken{}
	}
	guard := rawKey("0101", "0202")
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != guard {
		t.Fatalf("first reading identified as %v", id)
	}
	prior := retainedPower(t, c, "0202")
	assertConfigGuard(t, prior, "tibber/pulse/readings", guard)
	assertUntouched(t, c, powerConfig(guard))
	c = newFakeMQTTClient()
	m = newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, prior)
	if id := publishMeterIDs(t, m, c, "0101", ""); id != nil {
		t.Fatalf("attributed an unconfirmed alias across restart: %v", id)
	}
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != guard {
		t.Fatalf("failed to restore the confirmed historic pair: %v", id)
	}
	assertConfigGuard(t, retainedPower(t, c, "0202"), "tibber/pulse/readings", guard)
}

func assertUntouched(t *testing.T, c *fakeMQTTClient, topic string) {
	t.Helper()
	if msg, ok := c.message(topic); ok {
		t.Fatalf("unexpected publication on %s: %q", topic, msg.payload)
	}
}

func assertConfigGuard(t *testing.T, message *fakeMQTTMessage, stateTopic, guard string) {
	t.Helper()
	var cfg struct {
		StateTopic    string `json:"state_topic"`
		UniqueID      string `json:"unique_id"`
		ValueTemplate string `json:"value_template"`
	}
	if err := json.Unmarshal(message.payload, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.StateTopic != stateTopic || !strings.HasSuffix(message.topic, "/"+cfg.UniqueID+"/config") ||
		!strings.Contains(cfg.ValueTemplate, `value_json.get('meter_serial') == "`+guard+`"`) {
		t.Errorf("config %s has state_topic %q, unique_id %q and template %q", message.topic, cfg.StateTopic, cfg.UniqueID, cfg.ValueTemplate)
	}
}

func TestLateReplayAndLateAliasConfirmation(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	old := legacyMeterConfig(t, "0202")
	var deliver mqtt.MessageHandler
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token { deliver = h; return &fakeToken{} }
	if id := publishMeterIDs(t, m, c, "0101", ""); id != rawKey("0101", "") {
		t.Fatal(id)
	}
	deliver(c, old)
	if id := publishMeterIDs(t, m, c, "0101", ""); id != rawKey("0101", "") {
		t.Fatal("unrelated prior raw ID blocked fresh data", id)
	}
	assertUntouched(t, c, old.topic)
	guard := rawKey("0101", "0202")
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != guard {
		t.Fatal("untyped history changed meter attribution", id)
	}
	assertUntouched(t, c, old.topic)
	retainedPower(t, c, guard)
}

func TestColdRestartWithUnlinkedTypedIDs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		old       meterIDs
		start     meterIDs
		confirmed meterIDs
	}{
		{"old device", meterIDs{deviceID: "0202"}, meterIDs{serverID: "0101"}, meterIDs{"0101", "0202"}},
		{"old server", meterIDs{serverID: "0101"}, meterIDs{deviceID: "0202"}, meterIDs{"0101", "0202"}},
		{"device replaced", meterIDs{deviceID: "0202"}, meterIDs{serverID: "0101"}, meterIDs{"0101", "0404"}},
		{"server replaced", meterIDs{serverID: "0101"}, meterIDs{deviceID: "0202"}, meterIDs{"0303", "0202"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := tc.old.serverID + tc.old.deviceID
			history := historicRawConfig(t, "power_total", old, tc.old.serverID, tc.old.deviceID)
			c := newFakeMQTTClient()
			m := newTestMQTTSink(c, "homeassistant")
			replayConfigs(c, history)

			for _, ids := range []meterIDs{tc.start, {}} {
				if id := publishMeterIDs(t, m, c, ids.serverID, ids.deviceID); id != nil {
					t.Fatalf("unverified reading attributed to %v", id)
				}
			}
			if err := m.PublishBridgeUpdate(t.Context(), BridgeUpdate{}); err != nil {
				t.Fatal(err)
			}
			if id := publishedState(t, c, "tibber/pulse/diagnostics")["meter_serial"]; id != nil {
				t.Fatalf("unverified diagnostics attributed to %v", id)
			}
			for _, serial := range []string{old, tc.start.serverID, tc.start.deviceID} {
				if serial != "" {
					if msg, ok := c.message(powerConfig(serial)); ok {
						t.Fatalf("changed config before corroboration: %#v", msg)
					}
				}
			}

			want := rawKey(tc.confirmed.serverID, tc.confirmed.deviceID)
			if id := publishMeterIDs(t, m, c, tc.confirmed.serverID, tc.confirmed.deviceID); id != want {
				t.Fatalf("confirmed meter published as %v, want %s", id, want)
			}
			retainedPower(t, c, want)
			assertUntouched(t, c, history.topic)
		})
	}
}

func TestColdRestartResolvesNextComparableSingleton(t *testing.T) {
	for _, next := range []string{"0101", "0303"} {
		t.Run(next, func(t *testing.T) {
			first := newFakeMQTTClient()
			m := newTestMQTTSink(first, "homeassistant")
			publishMeterIDs(t, m, first, "0101", "")
			old := retainedPower(t, first, rawKey("0101", ""))
			c := newFakeMQTTClient()
			m = newTestMQTTSink(c, "homeassistant")
			replayConfigs(c, old)
			if id := publishMeterIDs(t, m, c, "", "0202"); id != nil {
				t.Fatal("attributed an unlinked device ID", id)
			}
			if id := publishMeterIDs(t, m, c, next, ""); id != rawKey(next, "") {
				t.Fatal("lost the now comparable server ID", id)
			}
			cfg := retainedPower(t, c, rawKey(next, ""))
			owner, ok := m.retainedOwner(cfg.topic, cfg.payload)
			if !ok || owner.meterIDs != (meterIDs{serverID: next}) {
				t.Fatalf("linked identifiers never observed together: %+v", owner)
			}
			if next != "0101" {
				if msg, ok := c.message(old.topic); !ok || !msg.retain || msg.payload != "" {
					t.Fatalf("did not retract confirmed predecessor: %#v", msg)
				}
			}
		})
	}
}

func TestCompetingPairAndTypedSingleton(t *testing.T) {
	pair := historicRawConfig(t, "power_total", "0101", "0101", "0202")
	single := historicRawConfig(t, "power_total", "0303", "0303", "")
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, pair, single)
	if id := publishMeterIDs(t, m, c, "", "0202"); id != nil {
		t.Fatal("assigned a device ID before the other owner's device ID was known", id)
	}
	for _, cfg := range []*fakeMQTTMessage{pair, single} {
		if msg, ok := c.message(cfg.topic); ok {
			t.Fatalf("changed potential owner's config: %#v", msg)
		}
	}
	if id := publishMeterIDs(t, m, c, "0303", "0202"); id != rawKey("0303", "0202") {
		t.Fatal("lost the now confirmed meter", id)
	}
}

func TestLegacySingletonAnchorCannotAuthorizePairedSensor(t *testing.T) {
	single := historicRawConfig(t, "power_total", "0202", "", "0202")
	paired := historicRawConfig(t, "energy_import_total", "0202", "0101", "0202")
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, single, paired)
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != rawKey("0101", "0202") {
		t.Fatal("failed to recognize the full wire pair", id)
	}
	assertUntouched(t, c, single.topic)
	assertUntouched(t, c, paired.topic)

	c = newFakeMQTTClient()
	m = newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, single, paired)
	// The historic pair identifies its server as 0101, allowing the other
	// server to publish under its own typed singleton guard.
	if id := publishMeterIDs(t, m, c, "0303", ""); id != rawKey("0303", "") {
		t.Fatal("failed to distinguish a replacement by its server ID", id)
	}
	assertUntouched(t, c, single.topic)
	assertUntouched(t, c, paired.topic)
}

func TestCompetingHistoricalPairsRequireAnotherID(t *testing.T) {
	history := []*fakeMQTTMessage{
		historicRawConfig(t, "power_total", "0202", "0101", "0202"),
		historicRawConfig(t, "power_total", "0303", "0303", "0202"),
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
	if id := publishMeterIDs(t, m, c, "0303", "0202"); id != rawKey("0303", "0202") {
		t.Fatal("failed to distinguish confirmed pair", id)
	}
}

func TestDifferentMetersSharingRawLiteral(t *testing.T) {
	first := newFakeMQTTClient()
	m := newTestMQTTSink(first, "homeassistant")
	publishMeterIDs(t, m, first, "", "0202")
	publishMeterIDs(t, m, first, "0101", "0202")
	history := historicRawConfig(t, "power_total", "0202", "0101", "0202")
	if id := publishMeterIDs(t, m, first, "0202", "0303"); id != rawKey("0202", "0303") {
		t.Fatalf("live replacement reused %v", id)
	}
	c := newFakeMQTTClient()
	m = newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, history)
	if id := publishMeterIDs(t, m, c, "0202", "0303"); id != rawKey("0202", "0303") {
		t.Fatalf("replacement reused registered key after restart: %v", id)
	}
	if msg, ok := c.message(history.topic); !ok || !msg.retain || msg.payload != "" {
		t.Errorf("confirmed prior meter's config was not retracted: %#v", msg)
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
	histServer := historicRawConfig(t, "power_total", "0101", "0101", "0202")
	histDevice := historicRawConfig(t, "power_total", "0202", "0101", "0202")

	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, histServer, histDevice)
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != rawKey("0101", "0202") {
		t.Fatalf("first publish selected %v", id)
	}
	assertConfigGuard(t, retainedPower(t, c, "0101"), "tibber/pulse/readings", rawKey("0101", "0202"))
	c.mu.Lock()
	delete(c.published, powerConfig("0101"))
	c.mu.Unlock()
	for i := range 20 {
		if id := publishMeterIDs(t, m, c, "", "0202"); id != rawKey("0101", "0202") {
			t.Fatalf("publish %d flapped to %v", i, id)
		}
		if _, ok := c.message(powerConfig("0101")); ok {
			t.Fatalf("publish %d re-announced discovery config", i)
		}
	}
}

func TestCompetingHistoricalPairsAsyncReplay(t *testing.T) {
	history := []*fakeMQTTMessage{
		historicRawConfig(t, "power_total", "0202", "0101", "0202"),
		historicRawConfig(t, "power_total", "0303", "0303", "0202"),
	}
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	m.initialReplayWait = time.Second
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		time.AfterFunc(5*time.Millisecond, func() { h(c, history[0]) })
		time.AfterFunc(450*time.Millisecond, func() { h(c, history[1]) })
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
	if id := publishMeterIDs(t, m, c, "0303", "0202"); id != rawKey("0303", "0202") {
		t.Fatal("failed to distinguish confirmed pair", id)
	}
}

func TestBlockedSerialDoesNotMaskValidCandidate(t *testing.T) {
	conflicting := historicRawConfig(t, "power_total", "0101", "0101", "9999")
	legacy0101 := legacySensorConfig(t, "0101", "energy_import_total", "192.168.1.5")
	legacy0202 := historicRawConfig(t, "power_total", "0202", "0101", "0202")

	for range 10 {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		replayConfigs(c, conflicting, legacy0101, legacy0202)
		if id := publishMeterIDs(t, m, c, "0101", "0202"); id != rawKey("0101", "0202") {
			t.Fatalf("failed to identify confirmed meter: %v", id)
		}
		assertConfigGuard(t, retainedPower(t, c, "0202"), "tibber/pulse/readings", rawKey("0101", "0202"))
	}
}

func TestLiveHandoverClearsRetractedHistory(t *testing.T) {
	histA := historicRawConfig(t, "power_total", "0101", "0101", "0202")

	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, histA)
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != rawKey("0101", "0202") {
		t.Fatalf("initial meter: %v", id)
	}
	if id := publishMeterIDs(t, m, c, "0303", "0404"); id != rawKey("0303", "0404") {
		t.Fatalf("second meter: %v", id)
	}
	if msg, ok := c.message(histA.topic); !ok || !msg.retain || msg.payload != "" {
		t.Fatalf("first meter config not retracted: %#v", msg)
	}
	if _, ok := m.history[histA.topic]; ok {
		t.Fatal("retracted config remained in m.history")
	}
	if id := publishMeterIDs(t, m, c, "0505", "0202"); id != rawKey("0505", "0202") {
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

func TestLateFullHistoryContradictsLegacySingleton(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	m.initialReplayWait = time.Millisecond
	singleton := historicRawConfig(t, "power_total", "0101", "0101", "")
	priorPair := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
	var deliver mqtt.MessageHandler
	c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
		deliver = h
		h(c, singleton)
		return &fakeToken{}
	}

	// The replacement shares the historic server ID. A full current pair
	// cannot confirm the missing field in the retained singleton.
	guard := rawKey("0101", "0303")
	for i := range 2 {
		if i == 1 {
			deliver(c, priorPair)
		}
		if id := publishMeterIDs(t, m, c, "0101", "0303"); id != guard {
			t.Fatalf("reading %d attributed to %v, want %s", i, id, guard)
		}
		assertUntouched(t, c, singleton.topic)
		assertUntouched(t, c, priorPair.topic)
		assertConfigGuard(t, retainedPower(t, c, guard), "tibber/pulse/readings", guard)
		if err := m.PublishBridgeUpdate(t.Context(), BridgeUpdate{}); err != nil {
			t.Fatal(err)
		}
		if id := publishedState(t, c, m.prefix+"/diagnostics")["meter_serial"]; id != guard {
			t.Fatalf("diagnostics attributed to %v, want %s", id, guard)
		}
	}
}

func TestSplitLegacyOwnershipAcrossMQTTSources(t *testing.T) {
	// Two installations of 1.0.54 with the same fallback serial could
	// overwrite global config topics independently for each sensor.
	power := historicRawConfigForSource(t, "site/a", "bridge-a", "power_total", "0101", "0101", "0202")
	energy := historicRawConfigForSource(t, "site/b", "bridge-b", "energy_import_total", "0101", "0101", "0303")
	deviceOwners := map[string]string{}
	for _, source := range []struct{ prefix, host, device string }{
		{"site/a", "bridge-a", "0202"},
		{"site/b", "bridge-b", "0303"},
	} {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		m.prefix, m.availabilityTopic = source.prefix, source.prefix+"/status"
		m.SetBridgeHost(source.host)
		replayConfigs(c, power, energy)
		if err := m.Publish(t.Context(), []sml.Reading{
			{Name: "server_id", Raw: "0101"}, {Name: "device_id", Raw: source.device},
			{Name: "power_total", Value: 7}, {Name: "energy_import_total", Value: 14},
		}); err != nil {
			t.Fatal(err)
		}
		guard := discovery.RawIdentifier(source.prefix, "0101", source.device)
		stateTopic := source.prefix + "/readings"
		if id := publishedState(t, c, stateTopic)["meter_serial"]; id != guard {
			t.Fatalf("%s published state guard %v, want %s", source.prefix, id, guard)
		}
		powerKey := guard
		if source.prefix == "site/a" {
			powerKey = "0101" // This source owns the historic full-pair power config.
		} else {
			assertUntouched(t, c, power.topic)
		}
		assertUntouched(t, c, energy.topic)
		scopedEnergyTopic := discovery.ConfigTopic("homeassistant", "energy_import_total", discovery.Sensors["energy_import_total"], discovery.Device{MeterSerial: guard})
		for _, topic := range []string{powerConfig(powerKey), scopedEnergyTopic} {
			config, ok := c.message(topic)
			if !ok || !config.retain || config.payload == "" {
				t.Fatalf("%s did not publish %s", source.prefix, topic)
			}
			assertConfigGuard(t, &fakeMQTTMessage{topic: topic, payload: []byte(config.payload)}, stateTopic, guard)
			var cfg struct {
				Device struct {
					Identifiers []string `json:"identifiers"`
				} `json:"device"`
			}
			if err := json.Unmarshal([]byte(config.payload), &cfg); err != nil || len(cfg.Device.Identifiers) == 0 {
				t.Fatalf("invalid device on %s: %v", topic, err)
			}
			for _, id := range cfg.Device.Identifiers {
				if owner, found := deviceOwners[id]; found && owner != source.prefix {
					t.Fatalf("%s and %s share HA device identifier %q", owner, source.prefix, id)
				}
				deviceOwners[id] = source.prefix
			}
		}
	}
}

func TestReturningMeterReusesItsScopedPair(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	var previous string
	for _, device := range []string{"0202", "0303", "0202"} {
		guard := rawKey("0101", device)
		if id := publishMeterIDs(t, m, c, "0101", device); id != guard {
			t.Fatalf("complete pair (0101,%s) received guard %v, want %s", device, id, guard)
		}
		assertConfigGuard(t, retainedPower(t, c, guard), "tibber/pulse/readings", guard)
		if previous != "" {
			if message, ok := c.message(powerConfig(previous)); !ok || !message.retain || message.payload != "" {
				t.Fatalf("previous pair %s was not retracted", previous)
			}
		}
		previous = guard
	}
}

func TestHandoverRetractsHistoricAnchorAfterLateSensor(t *testing.T) {
	power := historicRawConfig(t, "power_total", "0101", "0101", "0202")
	energy := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
	for range 20 {
		c := newFakeMQTTClient()
		m := newTestMQTTSink(c, "homeassistant")
		var deliver mqtt.MessageHandler
		c.subFunc = func(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
			deliver = h
			h(c, power)
			return &fakeToken{}
		}
		if err := m.Publish(t.Context(), []sml.Reading{
			{Name: "server_id", Raw: "0101"}, {Name: "device_id", Raw: "0202"}, {Name: "power_total", Value: 7},
		}); err != nil {
			t.Fatal(err)
		}
		deliver(c, energy)
		if err := m.Publish(t.Context(), []sml.Reading{
			{Name: "server_id", Raw: "0303"}, {Name: "device_id", Raw: "0404"}, {Name: "power_total", Value: 9},
		}); err != nil {
			t.Fatal(err)
		}
		for _, cfg := range []*fakeMQTTMessage{power, energy} {
			if msg, ok := c.message(cfg.topic); !ok || !msg.retain || msg.payload != "" {
				t.Fatalf("historic topic %s was not retracted on handover: %#v", cfg.topic, msg)
			}
		}
	}
}

type failNthTombstone struct {
	*fakeMQTTClient
	failOn  int
	count   int
	handler mqtt.MessageHandler
}

func (c *failNthTombstone) Subscribe(topic string, qos byte, h mqtt.MessageHandler) mqtt.Token {
	c.handler = h
	return c.fakeMQTTClient.Subscribe(topic, qos, h)
}

func (c *failNthTombstone) Publish(topic string, qos byte, retain bool, payload any) mqtt.Token {
	if s, ok := payload.(string); ok && s == "" {
		c.count++
		if c.count == c.failOn {
			return &fakeToken{err: context.DeadlineExceeded}
		}
		tok := c.fakeMQTTClient.Publish(topic, qos, retain, payload)
		if c.handler != nil {
			c.handler(c, liveConfigMessage{&fakeMQTTMessage{topic: topic}})
		}
		return tok
	}
	return c.fakeMQTTClient.Publish(topic, qos, retain, payload)
}

func TestStaleCleanupRetriesWithoutOrphaningHistoricSensors(t *testing.T) {
	power := historicRawConfig(t, "power_total", "0101", "0101", "0202")
	energy := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
	voltage := historicRawConfig(t, "voltage_l1", "0101", "0101", "0202")
	for _, failOn := range []int{1, 2, 3} {
		c := &failNthTombstone{fakeMQTTClient: newFakeMQTTClient(), failOn: failOn}
		m := newTestMQTTSink(c.fakeMQTTClient, "homeassistant")
		m.client = c
		replayConfigs(c.fakeMQTTClient, power, energy, voltage)
		readings := []sml.Reading{
			{Name: "server_id", Raw: "0303"}, {Name: "device_id", Raw: "0404"}, {Name: "power_total", Value: 9},
		}
		if err := m.Publish(t.Context(), readings); err == nil {
			t.Fatalf("failOn=%d: expected tombstone failure", failOn)
		}
		if err := m.Publish(t.Context(), readings); err != nil {
			t.Fatalf("failOn=%d: retry failed: %v", failOn, err)
		}
		for _, cfg := range []*fakeMQTTMessage{power, energy, voltage} {
			if msg, ok := c.message(cfg.topic); !ok || !msg.retain || msg.payload != "" {
				t.Fatalf("failOn=%d: historic topic %s was orphaned: %#v", failOn, cfg.topic, msg)
			}
		}
	}
}

func TestLateLegacySensorAfterConfirmedAnchorRetraction(t *testing.T) {
	power := historicRawConfig(t, "power_total", "0101", "0101", "0202")
	energy := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
	const fnnID = "0a014c475a010000007b"
	for _, tt := range []struct {
		name        string
		initial     meterIDs
		full        meterIDs
		fnn         string
		wantRetract bool
	}{
		{"same pair", meterIDs{"0303", "0404"}, meterIDs{"0303", "0404"}, "", true},
		{"server gains device", meterIDs{"0303", ""}, meterIDs{"0303", "0404"}, "", true},
		{"device gains server", meterIDs{"", "0404"}, meterIDs{"0303", "0404"}, "", true},
		{"device gains FNN server", meterIDs{"", "0404"}, meterIDs{fnnID, "0404"}, "LGZ-123", true},
		{"full pair gains FNN serial", meterIDs{fnnID, fnnID}, meterIDs{fnnID, fnnID}, "LGZ-123", true},
		{"FNN server matches but device changed", meterIDs{fnnID, fnnID}, meterIDs{fnnID, "0404"}, "LGZ-123", false},
		{"device matches but FNN server changed", meterIDs{"0303", "0404"}, meterIDs{fnnID, "0404"}, "LGZ-123", false},
		{"different meter shares ID across types", meterIDs{"0303", ""}, meterIDs{"0505", "0303"}, "", false},
		{"return to old meter", meterIDs{"", "0404"}, meterIDs{"0101", "0202"}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeMQTTClient()
			m := newTestMQTTSink(c, "homeassistant")
			var deliver mqtt.MessageHandler
			c.subFunc = func(_ string, _ byte, handler mqtt.MessageHandler) mqtt.Token {
				deliver = handler
				handler(c, power)
				return &fakeToken{}
			}
			publishMeterIDs(t, m, c, tt.initial.serverID, tt.initial.deviceID)
			if msg, ok := c.message(power.topic); !ok || !msg.retain || msg.payload != "" {
				t.Fatal("the previous meter's verified anchor was not retracted")
			}
			readings := []sml.Reading{
				{Name: "server_id", Raw: tt.full.serverID}, {Name: "device_id", Raw: tt.full.deviceID}, {Name: "power_total", Value: 9},
			}
			if tt.fnn != "" {
				readings = append(readings, sml.Reading{Name: "meter_serial", Raw: tt.fnn})
			}
			if err := m.Publish(t.Context(), readings); err != nil {
				t.Fatal(err)
			}
			deliver(c, energy)
			if err := m.Publish(t.Context(), readings); err != nil {
				t.Fatal(err)
			}
			if !tt.wantRetract {
				assertUntouched(t, c, energy.topic)
			} else if msg, ok := c.message(energy.topic); !ok || !msg.retain || msg.payload != "" {
				t.Fatal("orphaned energy config after its verified anchor was retracted")
			}
		})
	}
}

func TestColdFNNIdentificationRetiresConfirmedGlobalRawTopics(t *testing.T) {
	const raw = "0a014c475a010000007b"
	const serial = "LGZ-123"
	power := historicRawConfig(t, "power_total", raw, raw, raw)
	energy := historicRawConfig(t, "energy_import_total", raw, raw, raw)
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	replayConfigs(c, power, energy)
	if err := m.Publish(t.Context(), []sml.Reading{
		{Name: "server_id", Raw: raw}, {Name: "device_id", Raw: raw}, {Name: "meter_serial", Raw: serial},
		{Name: "power_total", Value: 9}, {Name: "energy_import_total", Value: 200},
	}); err != nil {
		t.Fatal(err)
	}
	if id := publishedState(t, c, m.prefix+"/readings")["meter_serial"]; id != serial {
		t.Fatalf("readings attributed to %v, want %s", id, serial)
	}
	for _, old := range []*fakeMQTTMessage{power, energy} {
		if msg, ok := c.message(old.topic); !ok || !msg.retain || msg.payload != "" {
			t.Errorf("superseded raw config retained on %s", old.topic)
		}
	}
	assertConfigGuard(t, retainedPower(t, c, serial), m.prefix+"/readings", serial)
}

func TestReplacementSingletonSharingOtherTypeLiteral(t *testing.T) {
	c := newFakeMQTTClient()
	m := newTestMQTTSink(c, "homeassistant")
	var deliver mqtt.MessageHandler
	c.subFunc = func(_ string, _ byte, handler mqtt.MessageHandler) mqtt.Token {
		deliver = handler
		return &fakeToken{}
	}
	publishMeterIDs(t, m, c, "", "0202")
	first := rawKey("0101", "0202")
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != first {
		t.Fatal("missing initial confirmed pair", id)
	}
	second := rawKey("0202", "")
	for range 3 {
		if id := publishMeterIDs(t, m, c, "0202", ""); id != second {
			t.Fatalf("new server ID collided with old device ID: got %v, want %s", id, second)
		}
	}
	// The same legacy serial string can refer to a third, different pair.
	// Retiring the first meter did not rule out that competing owner.
	deliver(c, historicRawConfig(t, "power_total", "0202", "0202", "0505"))
	if id := publishMeterIDs(t, m, c, "0202", ""); id != nil {
		t.Fatalf("ignored a competing history sharing the old serial literal: %v", id)
	}
	if id := publishMeterIDs(t, m, c, "0101", "0202"); id != first {
		t.Fatal("returning physical pair lost its scoped identity", id)
	}
}

func TestLateLegacyRetractionExpires(t *testing.T) {
	for _, event := range []string{"new anchor owner", "new session", "return to previous meter", "different pair"} {
		t.Run(event, func(t *testing.T) {
			power := historicRawConfig(t, "power_total", "0101", "0101", "0202")
			energy := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
			c := newFakeMQTTClient()
			m := newTestMQTTSink(c, "homeassistant")
			var deliver mqtt.MessageHandler
			c.subFunc = func(_ string, _ byte, handler mqtt.MessageHandler) mqtt.Token {
				if deliver == nil {
					handler(c, power)
				}
				deliver = handler
				return &fakeToken{}
			}
			publishMeterIDs(t, m, c, "0303", "0404")
			current := meterIDs{"0303", "0404"}
			switch event {
			case "new anchor owner":
				foreign := *power
				foreign.payload = []byte(strings.ReplaceAll(string(power.payload), "tibber/pulse/readings", "other/readings"))
				deliver(c, liveConfigMessage{&foreign})
			case "new session":
				m.subscribed = false
				publishMeterIDs(t, m, c, current.serverID, current.deviceID)
			case "return to previous meter":
				current = meterIDs{"0101", "0202"}
			case "different pair":
				energy = historicRawConfig(t, "energy_import_total", "0101", "0101", "9999")
			}
			deliver(c, energy)
			publishMeterIDs(t, m, c, current.serverID, current.deviceID)
			if msg, ok := c.message(energy.topic); ok {
				t.Fatalf("changed an unverified global topic: %#v", msg)
			}
		})
	}
}

type updateDuringRetraction struct {
	*fakeMQTTClient
	afterFirst func(string)
}

func (c *updateDuringRetraction) Publish(topic string, qos byte, retain bool, payload any) mqtt.Token {
	tok := c.fakeMQTTClient.Publish(topic, qos, retain, payload)
	if retain && payload == "" && c.afterFirst != nil {
		update := c.afterFirst
		c.afterFirst = nil
		update(topic)
	}
	return tok
}

func TestHandoverHonorsBufferedOwnerChange(t *testing.T) {
	for _, affected := range []string{"sensor", "anchor"} {
		t.Run(affected, func(t *testing.T) {
			power := historicRawConfig(t, "power_total", "0101", "0101", "0202")
			energy := historicRawConfig(t, "energy_import_total", "0101", "0101", "0202")
			voltage := historicRawConfig(t, "voltage_l1", "0101", "0101", "0202")
			c := &updateDuringRetraction{fakeMQTTClient: newFakeMQTTClient()}
			m := newTestMQTTSink(c.fakeMQTTClient, "homeassistant")
			m.client = c
			var deliver mqtt.MessageHandler
			c.subFunc = func(_ string, _ byte, handler mqtt.MessageHandler) mqtt.Token {
				deliver = handler
				for _, cfg := range []*fakeMQTTMessage{power, energy, voltage} {
					handler(c, cfg)
				}
				return &fakeToken{}
			}
			publishMeterIDs(t, m, c.fakeMQTTClient, "0101", "0202")
			var protected string
			c.afterFirst = func(first string) {
				other := voltage
				if first == other.topic {
					other = energy
				}
				protected = other.topic
				if affected == "anchor" {
					other = power
				}
				foreign := *other
				foreign.payload = []byte(strings.ReplaceAll(string(other.payload), "tibber/pulse/readings", "other/readings"))
				deliver(c, liveConfigMessage{&foreign})
			}
			publishMeterIDs(t, m, c.fakeMQTTClient, "0303", "0404")
			if msg, ok := c.message(protected); protected == "" || !ok || msg.payload == "" {
				t.Fatalf("retracted sensor after the %s changed owners: %s (%#v)", affected, protected, msg)
			}
			if affected == "anchor" {
				if msg, ok := c.message(power.topic); !ok || msg.payload == "" {
					t.Fatal("retracted the new owner's anchor")
				}
			}
		})
	}
}
