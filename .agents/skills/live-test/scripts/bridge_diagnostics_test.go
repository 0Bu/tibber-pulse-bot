package livetest

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/0Bu/tibber-pulse-bot/internal/pulse"
)

// run_live_test.sh runs this test explicitly against the selected bridge.
func TestBridgeDiagnostics(t *testing.T) {
	host := os.Getenv("LIVE_TEST_BRIDGE_HOST")
	bridgePassword := os.Getenv("TIBBER_PULSE_PASSWORD")
	nodeID, err := strconv.Atoi(os.Getenv("LIVE_TEST_NODE_ID"))
	if host == "" || bridgePassword == "" || err != nil || nodeID < 1 {
		t.Fatal("live bridge host, password and positive node ID required")
	}
	c := pulse.NewClient(host, bridgePassword, nodeID)

	status, err := c.FetchStatus(t.Context())
	if err != nil {
		t.Fatalf("WiFi status: %v", err)
	}
	if status.WiFi.RSSI == nil {
		t.Fatal("Missing WiFi RSSI")
	}
	t.Logf("WiFi RSSI=%d dBm", *status.WiFi.RSSI)

	node, err := c.FetchNode(t.Context())
	if err != nil {
		t.Fatalf("node %d: %v", nodeID, err)
	}
	if node.Available == nil {
		t.Fatalf("Missing availability for node %d", nodeID)
	}
	t.Logf("Node %d available=%t", nodeID, *node.Available)

	metrics, err := c.FetchMetrics(t.Context())
	if metrics == (pulse.Metrics{}) {
		t.Fatalf("No supported bridge metrics received: %v", err)
	}
	if err != nil {
		t.Logf("Partial bridge metrics: %v", err)
	}
	sample := struct {
		Voltage *float64 `json:"battery_voltage,omitempty"`
		Temp    *float64 `json:"temperature,omitempty"`
		RSSI    *float64 `json:"rssi,omitempty"`
		Corrupt *int     `json:"corrupt_readings,omitempty"`
	}{metrics.BatteryVoltage, metrics.Temperature, metrics.AvgRSSI, metrics.MeterCorruptCountRecv}
	data, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Metrics:  %s", data)

	if path := os.Getenv("LIVE_TEST_SML_CAPTURE"); path != "" {
		writePollCapture(t, c, path)
	}
}

func writePollCapture(t *testing.T, c *pulse.Client, path string) {
	t.Helper()
	for attempt := 1; attempt <= 5; attempt++ {
		capture, err := c.FetchTelegramCapture(t.Context())
		if err == nil {
			if err := os.WriteFile(path, capture.Payload, 0600); err != nil {
				t.Fatalf("write HTTP capture: %v", err)
			}
			t.Logf("HTTP data: %s (%d bytes, %d telegrams)", capture.Endpoint, len(capture.Payload), len(capture.Telegrams))
			return
		}
		if pulse.IsPermanent(err) || attempt == 5 {
			t.Fatalf("HTTP poll: %v", err)
		}
		time.Sleep(time.Second)
	}
}
