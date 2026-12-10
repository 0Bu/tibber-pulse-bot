package discovery

import (
	"strings"
	"testing"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"LGZ-81199038", "lgz_81199038"},
		{"abc123", "abc123"},
		{"A.B:C*D", "a_b_c_d"},
		{"30FB10FFFE9326A9", "30fb10fffe9326a9"},
	}
	for _, tt := range tests {
		if got := sanitize(tt.in); got != tt.want {
			t.Errorf("sanitize(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestManufacturerName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"LGZ", "Landis+Gyr"},
		{"lgz", "Landis+Gyr"},
		{"ESY", "EasyMeter"},
		{"HAG", "Hager"},
		{"dzg", "DZG Metering"},
		{"LOG", "Logarex"},
		{"", "Tibber"},
		{"XYZ", "XYZ"}, // unknown passes through
	}
	for _, tt := range tests {
		if got := manufacturerName(tt.in); got != tt.want {
			t.Errorf("manufacturerName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestBuildConfig(t *testing.T) {
	dev := Device{MeterSerial: "LGZ-81199038", Manufacturer: "LGZ", BridgeHost: "192.168.1.5"}
	spec := Sensors["power_total"]
	cfg := BuildConfig("power_total", spec, dev, "tibber/pulse/readings")

	if cfg["unique_id"] != "tibber_pulse_lgz_81199038_power_total" {
		t.Errorf("unique_id = %v", cfg["unique_id"])
	}
	if cfg["state_topic"] != "tibber/pulse/readings" {
		t.Errorf("state_topic = %v", cfg["state_topic"])
	}
	if cfg["default_entity_id"] != "sensor.tibber_pulse_lgz_81199038_power_total" {
		t.Errorf("default_entity_id = %v", cfg["default_entity_id"])
	}
	if cfg["value_template"] != `{% set v = value_json.get("power_total") if value_json.get('meter_serial') == "LGZ-81199038" else none %}{{ v if v is not none else 'None' }}` {
		t.Errorf("value_template = %v", cfg["value_template"])
	}
	device := cfg["device"].(map[string]any)
	if device["configuration_url"] != "http://192.168.1.5/" {
		t.Errorf("configuration_url = %v", device["configuration_url"])
	}
	if _, hasVia := device["via_device"]; hasVia {
		t.Error("combined device must not have via_device")
	}
}

func TestDiagnosticConfig(t *testing.T) {
	dev := Device{MeterSerial: "LGZ-81199038"}
	spec := Diagnostics["bridge_available"]
	cfg := BuildConfig("bridge_available", spec, dev, "tibber/pulse/diagnostics")
	if cfg["entity_category"] != "diagnostic" {
		t.Errorf("entity_category = %v", cfg["entity_category"])
	}
	if cfg["value_template"] != `{% set v = value_json.get("bridge_available") if value_json.get('meter_serial') == "LGZ-81199038" else none %}{{ 'ON' if v is true else 'OFF' if v is false else 'None' }}` {
		t.Errorf("value_template = %v", cfg["value_template"])
	}
	if _, ok := cfg["unit_of_measurement"]; ok {
		t.Error("empty unit must be omitted")
	}
}

func TestConfigTopic(t *testing.T) {
	dev := Device{MeterSerial: "LGZ-81199038"}
	got := ConfigTopic("homeassistant", "power_total", Sensors["power_total"], dev)
	want := "homeassistant/sensor/tibber_pulse_lgz_81199038_power_total/config"
	if got != want {
		t.Errorf("ConfigTopic = %q, want %q", got, want)
	}
	got = ConfigTopic("homeassistant", "bridge_available", Diagnostics["bridge_available"], dev)
	want = "homeassistant/binary_sensor/tibber_pulse_lgz_81199038_bridge_available/config"
	if got != want {
		t.Errorf("diagnostic ConfigTopic = %q, want %q", got, want)
	}
}

func TestBuildConfigWithOptions(t *testing.T) {
	dev := Device{MeterSerial: "LGZ-81199038"}
	spec := Sensors["power_total"]
	opts := EntityOptions{
		AvailabilityTopic: "tibber/pulse/status",
		ExpireAfter:       45,
	}
	cfg := BuildConfig("power_total", spec, dev, "tibber/pulse/readings", opts)
	if cfg["availability_topic"] != "tibber/pulse/status" {
		t.Errorf("availability_topic = %v", cfg["availability_topic"])
	}
	if cfg["payload_available"] != "online" {
		t.Errorf("payload_available = %v", cfg["payload_available"])
	}
	if cfg["payload_not_available"] != "offline" {
		t.Errorf("payload_not_available = %v", cfg["payload_not_available"])
	}
	if cfg["expire_after"] != 45 {
		t.Errorf("expire_after = %v", cfg["expire_after"])
	}
}

func TestRawRegistryIdentity(t *testing.T) {
	server, device := strings.Repeat("ab", 17), strings.Repeat("cd", 30)
	source := strings.Repeat("meters/house/", 50)
	id := RawIdentifier(source, server, device)
	s, d, ok := ParseRawIdentifier(id, source)
	if !ok || s != RawToken(server) || d != RawToken(device) {
		t.Fatalf("raw identifier decoded incorrectly: %q, %q, %t", s, d, ok)
	}
	if _, _, ok := ParseRawIdentifier(id, source+"x"); ok {
		t.Fatal("foreign source accepted")
	}
	for _, different := range []string{
		RawIdentifier(source+"x", server, device),
		RawIdentifier(source, device, server),
		RawIdentifier(source, server, ""),
		RawIdentifier(source, "", device),
	} {
		if different == id {
			t.Fatal("two observations shared a registry identity")
		}
	}
	if RawIdentifier("house/1", server, device) == RawIdentifier("house_1", server, device) {
		t.Fatal("punctuation in MQTT prefixes collapsed two identities")
	}
	dev := Device{MeterSerial: server, RegistryID: id}
	cfg := BuildConfig("bridge_meter_errors", SensorSpec{}, dev, "house/diagnostics")
	info := cfg["device"].(map[string]any)
	if ids := info["identifiers"].([]string); len(ids) != 1 || ids[0] != id || info["serial_number"] != server {
		t.Fatalf("unexpected HA device: %v", info)
	}
	if len(cfg["default_entity_id"].(string)) > 255 || len(id) > 255 {
		t.Fatal("valid long inputs exceeded Home Assistant's identifier limit")
	}
}
