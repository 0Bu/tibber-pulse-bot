package pulse

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCleanHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"192.168.1.50", "192.168.1.50"},
		{"http://192.168.1.50", "192.168.1.50"},
		{"HTTP://192.168.1.50/", "192.168.1.50"},
		{"http://192.168.1.50/", "192.168.1.50"},
		{"bridge.local:8080", "bridge.local:8080"},
		{"ws://10.0.0.1/ws", "10.0.0.1"},
		{"::1", "[::1]"},
		{"http://[::1]:8080", "[::1]:8080"},
		{"  192.168.1.100  ", "192.168.1.100"},
	}
	for _, tc := range cases {
		if got, err := parseHost(tc.in); err != nil || got != tc.want {
			t.Errorf("cleanHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHTTPClientEndpoints(t *testing.T) {
	telegram := testTelegram(t)
	const testPass = "secret123"
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+testPass))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != expectedAuth {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/data.json":
			if r.URL.Query().Get("node_id") != "1" {
				http.Error(w, "Missing node_id", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(telegram)

		case "/metrics.json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"node_status": {
					"node_battery_voltage": 3.61,
					"node_temperature": 21.5,
					"node_avg_rssi": -65.0
				},
				"hub_attachments": {
					"meter_corrupt_reading_count_recv": 4
				}
			}`))

		case "/nodes.json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{
					"node_id": 1,
					"eui": "0011223344556677",
					"available": true,
					"last_data_ms": 2500
				},
				{
					"node_id": 2,
					"eui": "8899aabbccddeeff",
					"available": false,
					"last_data_ms": 10000
				}
			]`))

		case "/status.json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"wifi_status": {
					"rssi": -55
				}
			}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Test with server URL (testing prefix stripping)
	client := NewClient(server.URL, testPass, 1)

	ctx := context.Background()

	t.Run("FetchTelegrams", func(t *testing.T) {
		frames, err := client.FetchTelegrams(ctx)
		if err != nil {
			t.Fatalf("FetchTelegrams error: %v", err)
		}
		if len(frames) != 1 {
			t.Fatalf("got %d decoded telegrams, want 1", len(frames))
		}
	})

	t.Run("FetchMetrics", func(t *testing.T) {
		metrics, err := client.FetchMetrics(ctx)
		if err != nil {
			t.Fatalf("FetchMetrics error: %v", err)
		}
		checkMeasurement(t, metrics.BatteryVoltage, 3.61)
		checkMeasurement(t, metrics.Temperature, 21.5)
		checkMeasurement(t, metrics.AvgRSSI, -65.0)
		checkMeasurement(t, metrics.MeterCorruptCountRecv, 4)
	})

	t.Run("FetchNode existing", func(t *testing.T) {
		node, err := client.FetchNode(ctx)
		if err != nil {
			t.Fatalf("FetchNode error: %v", err)
		}
		if node.EUI != "0011223344556677" {
			t.Errorf("EUI = %q, want 0011223344556677", node.EUI)
		}
		checkMeasurement(t, node.Available, true)
		checkMeasurement(t, node.LastDataMS, 2500)
	})

	t.Run("FetchNode missing nodeID", func(t *testing.T) {
		clientNode3 := NewClient(server.URL, testPass, 3)
		_, err := clientNode3.FetchNode(ctx)
		if err == nil {
			t.Fatal("want error for missing node 3, got nil")
		}
	})

	t.Run("FetchStatus", func(t *testing.T) {
		status, err := client.FetchStatus(ctx)
		if err != nil {
			t.Fatalf("FetchStatus error: %v", err)
		}
		checkMeasurement(t, status.WiFi.RSSI, -55)
	})

	t.Run("Authentication failure", func(t *testing.T) {
		badClient := NewClient(server.URL, "wrongpass", 1)
		_, err := badClient.FetchTelegrams(ctx)
		if err == nil {
			t.Fatal("want HTTP 401 error, got nil")
		}
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("expected ErrUnauthorized, got: %v", err)
		}
		if !IsPermanent(err) {
			t.Errorf("expected IsPermanent to report true for %v", err)
		}
	})
}

func TestFetchMetricsHardwareFormat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"node_status": {
				"battery_voltage": 2.973,
				"temperature": 25.33,
				"avg_rssi": -60.58
			},
			"hub_attachments": {
				"meter_corrupt_reading_count_recv": 7
			}
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	m, err := client.FetchMetrics(context.Background())
	if err != nil {
		t.Fatalf("FetchMetrics error: %v", err)
	}
	checkMeasurement(t, m.BatteryVoltage, 2.973)
	checkMeasurement(t, m.Temperature, 25.33)
	checkMeasurement(t, m.AvgRSSI, -60.58)
	checkMeasurement(t, m.MeterCorruptCountRecv, 7)
}

func TestFetchNodeSingleObjectFormat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"node_id": 1,
			"eui": "0011223344556677",
			"available": true,
			"last_data_ms": 3200
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	node, err := client.FetchNode(context.Background())
	if err != nil {
		t.Fatalf("FetchNode error: %v", err)
	}
	if node.EUI != "0011223344556677" {
		t.Errorf("EUI = %q, want 0011223344556677", node.EUI)
	}
	checkMeasurement(t, node.Available, true)
	checkMeasurement(t, node.LastDataMS, 3200)
}

func TestFetchNodeSingleObjectFormatMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"node_id": 2,
			"eui": "0011223344556677",
			"available": true,
			"last_data_ms": 3200
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	_, err := client.FetchNode(context.Background())
	if err == nil {
		t.Fatal("want error for mismatched nodeID in single object, got nil")
	}
	if !strings.Contains(err.Error(), "node 1 not found in /nodes.json") {
		t.Errorf("error = %v, want 'node 1 not found in /nodes.json'", err)
	}
}

func TestIsPeerCloseNilSafety(t *testing.T) {
	if isPeerClose(nil) {
		t.Error("isPeerClose(nil) must return false")
	}
}

func TestModernFirmwareEndpoints(t *testing.T) {
	telegram := testTelegram(t)
	nodeDataHits := 0
	nodeMetricsHits := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/node_data.json":
			nodeDataHits++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(telegram)
		case "/node_metrics.json":
			nodeMetricsHits++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"node": {
					"node_id": 1,
					"battery_voltage": 2.95,
					"temperature": 23.67,
					"avg_rssi": -55.9
				},
				"ir": {
					"invalid_meter_readings_count": 0,
					"valid_meter_readings_count": 300
				},
				"hub": {
					"meter_pkg_count_received": 28495,
					"meter_msg_count_received": 17534,
					"meter_corrupt_reading_count_received_delta": 0
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	ctx := context.Background()

	// 1. FetchTelegrams hits /node_data.json
	frames, err := client.FetchTelegrams(ctx)
	if err != nil {
		t.Fatalf("FetchTelegrams error: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("got %d decoded telegrams, want 1", len(frames))
	}
	if nodeDataHits != 1 {
		t.Errorf("nodeDataHits = %d, want 1", nodeDataHits)
	}

	// 2. Subsequent FetchTelegrams uses cached endpoint
	_, err = client.FetchTelegrams(ctx)
	if err != nil {
		t.Fatalf("second FetchTelegrams error: %v", err)
	}
	if nodeDataHits != 2 {
		t.Errorf("nodeDataHits = %d, want 2", nodeDataHits)
	}

	// 3. FetchMetrics hits /node_metrics.json and parses new schema
	m, err := client.FetchMetrics(ctx)
	if err != nil {
		t.Fatalf("FetchMetrics error: %v", err)
	}
	checkMeasurement(t, m.BatteryVoltage, 2.95)
	checkMeasurement(t, m.Temperature, 23.67)
	checkMeasurement(t, m.AvgRSSI, -55.9)
	checkMeasurement(t, m.MeterCorruptCountRecv, 0)
	if nodeMetricsHits != 1 {
		t.Errorf("nodeMetricsHits = %d, want 1", nodeMetricsHits)
	}

	// 4. Subsequent FetchMetrics uses cached endpoint
	_, err = client.FetchMetrics(ctx)
	if err != nil {
		t.Fatalf("second FetchMetrics error: %v", err)
	}
	if nodeMetricsHits != 2 {
		t.Errorf("nodeMetricsHits = %d, want 2", nodeMetricsHits)
	}
}

func TestLegacyFirmwareFallback(t *testing.T) {
	telegram := testTelegram(t)
	legacyDataHits := 0
	legacyMetricsHits := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data.json":
			legacyDataHits++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(telegram)
		case "/metrics.json":
			legacyMetricsHits++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"node_status": {
					"battery_voltage": 3.61,
					"temperature": 21.5,
					"avg_rssi": -65.0
				},
				"hub_attachments": {
					"meter_corrupt_reading_count_recv": 3
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	ctx := context.Background()

	// Modern endpoint fails (404), falls back to legacy /data.json
	frames, err := client.FetchTelegrams(ctx)
	if err != nil {
		t.Fatalf("FetchTelegrams error: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("got %d decoded telegrams, want 1", len(frames))
	}
	if legacyDataHits != 1 {
		t.Errorf("legacyDataHits = %d, want 1", legacyDataHits)
	}

	// Subsequent FetchTelegrams uses cached /data.json without testing /node_data.json
	_, err = client.FetchTelegrams(ctx)
	if err != nil {
		t.Fatalf("second FetchTelegrams error: %v", err)
	}
	if legacyDataHits != 2 {
		t.Errorf("legacyDataHits = %d, want 2", legacyDataHits)
	}

	// Modern endpoint fails (404), falls back to legacy /metrics.json
	m, err := client.FetchMetrics(ctx)
	if err != nil {
		t.Fatalf("FetchMetrics error: %v", err)
	}
	checkMeasurement(t, m.BatteryVoltage, 3.61)
	checkMeasurement(t, m.MeterCorruptCountRecv, 3)
	if legacyMetricsHits != 1 {
		t.Errorf("legacyMetricsHits = %d, want 1", legacyMetricsHits)
	}
}

func TestEndpointCacheInvalidationOn404(t *testing.T) {
	telegram := testTelegram(t)
	modernActive := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !modernActive {
			// Legacy firmware active
			if r.URL.Path == "/data.json" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(telegram)
				return
			}
		} else {
			// Firmware updated to modern
			if r.URL.Path == "/node_data.json" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat(telegram, 2))
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := NewClient(server.URL, "pass", 1)
	ctx := context.Background()

	// Initial poll caches /data.json
	frames, err := client.FetchTelegrams(ctx)
	if err != nil || len(frames) != 1 {
		t.Fatalf("expected one legacy telegram, got %d, err=%v", len(frames), err)
	}

	// Firmware update occurs: /data.json now returns 404, /node_data.json is active
	modernActive = true

	frames, err = client.FetchTelegrams(ctx)
	if err != nil || len(frames) != 2 {
		t.Fatalf("expected two modern telegrams, got %d, err=%v", len(frames), err)
	}
}

func checkMeasurement[T comparable](t *testing.T, got *T, want T) {
	t.Helper()
	if got == nil {
		t.Errorf("missing measurement, want %v", want)
	} else if *got != want {
		t.Errorf("got %v, want %v", *got, want)
	}
}

func TestRejectInvalidBridgeAddresses(t *testing.T) {
	for _, address := range []string{"https://example.test", "WSS://example.test/ws", "http://example.test/path", "http://", "http://a:b@example.org", "host:65536"} {
		if ValidateHost(address) == nil {
			t.Errorf("accepted %q", address)
		}
		client := NewClient(address, "test", 1)
		if _, err := client.FetchTelegrams(t.Context()); !errors.Is(err, client.hostErr) || err == nil {
			t.Errorf("FetchTelegrams(%q): %v", address, err)
		}
		if err := client.StreamFrames(t.Context(), 0, nil); !errors.Is(err, client.hostErr) || err == nil {
			t.Errorf("StreamFrames(%q): %v", address, err)
		}
	}
}

func testTelegram(t *testing.T) []byte {
	t.Helper()
	telegram, err := os.ReadFile("../sml/testdata/power-minus-one.sml")
	if err != nil {
		t.Fatal(err)
	}
	return telegram
}

func TestFetchTelegramsSkipsUnusableData(t *testing.T) {
	telegram := testTelegram(t)
	for _, tc := range []struct {
		name  string
		reply []byte
	}{
		{"empty", nil},
		{"HTML", []byte("<!doctype html><title>Bridge</title>")},
		{"JSON error", []byte(`{"error":"unknown endpoint"}`)},
		{"truncated SML", telegram[:16]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modernHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/node_data.json" {
					modernHits.Add(1)
					_, _ = w.Write(tc.reply)
					return
				}
				_, _ = w.Write(telegram)
			}))
			defer server.Close()
			client := NewClient(server.URL, "test", 1)
			for range 2 {
				frames, err := client.FetchTelegrams(t.Context())
				if err != nil || len(frames) != 1 || frames[0][0].Value != -1 {
					t.Fatalf("got %v, err=%v", frames, err)
				}
			}
			if modernHits.Load() != 1 {
				t.Errorf("did not cache valid legacy endpoint")
			}
		})
	}
}

func TestHTTPResponseLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", maxBridgeResponse+1))
	}))
	defer server.Close()
	_, err := NewClient(server.URL, "test", 1).FetchTelegrams(t.Context())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size error, got %v", err)
	}
}

func TestMetricsPresence(t *testing.T) {
	for _, input := range []string{`{}`, `null`, `{"node":{"temperature":"n/a"}}`, `{"hub":{"meter_corrupt_reading_count_received_delta":5}}`} {
		if _, err := parseMetrics([]byte(input), 1); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for _, body := range []string{`{"battery_voltage":0}`, `{"node":{"battery_voltage":0},"hub":{"meter_corrupt_reading_count_received_delta":3}}`} {
		m, err := parseMetrics([]byte(body), 1)
		if err != nil {
			t.Fatal(err)
		}
		checkMeasurement(t, m.BatteryVoltage, 0)
		if m.Temperature != nil || m.AvgRSSI != nil || m.MeterCorruptCountRecv != nil {
			t.Errorf("unexpected measurements for %s", body)
		}
	}
}

func TestMetricsFallsBackOnUnknownSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/node_metrics.json" {
			_, _ = io.WriteString(w, "<html>Bridge</html>")
			return
		}
		_, _ = io.WriteString(w, `{"node_status":{"node_temperature":0}}`)
	}))
	defer server.Close()
	m, err := NewClient(server.URL, "test", 1).FetchMetrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkMeasurement(t, m.Temperature, 0)
}

func TestOptionalNodeAndStatusFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes.json":
			_, _ = io.WriteString(w, `[{"node_id":1,"available":false}]`)
		case "/status.json":
			_, _ = io.WriteString(w, `{"wifi_status":{}}`)
		}
	}))
	defer server.Close()
	client := NewClient(server.URL, "test", 1)
	n, err := client.FetchNode(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkMeasurement(t, n.Available, false)
	if n.LastDataMS != nil {
		t.Error("absent last_data_ms was filled")
	}
	s, err := client.FetchStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.WiFi.RSSI != nil {
		t.Error("absent rssi was filled")
	}
}

func TestFetchTelegramsReplacesCachedUnusableRoute(t *testing.T) {
	telegram := testTelegram(t)
	var modernHits, legacyHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/node_data.json" {
			if modernHits.Add(1) > 1 {
				_, _ = io.WriteString(w, `{"error":"unavailable"}`)
				return
			}
		} else {
			legacyHits.Add(1)
		}
		_, _ = w.Write(telegram)
	}))
	defer server.Close()
	client := NewClient(server.URL, "test", 1)
	for range 3 {
		if _, err := client.FetchTelegrams(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if modernHits.Load() != 2 || legacyHits.Load() != 2 {
		t.Errorf("modern requests=%d, legacy requests=%d; want 2 each", modernHits.Load(), legacyHits.Load())
	}
}

func TestFetchTelegramsSkipsInvalidHTTPBody(t *testing.T) {
	telegram := testTelegram(t)
	for _, tc := range []struct {
		name string
		send func(http.ResponseWriter)
	}{
		{"incomplete", func(w http.ResponseWriter) {
			// Even complete frames in a truncated HTTP batch must not be emitted twice.
			w.Header().Set("Content-Length", strconv.Itoa(len(telegram)+1))
			_, _ = w.Write(telegram)
		}},
		{"oversized", func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, strings.Repeat("x", maxBridgeResponse+1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modernHits, legacyHits atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/node_data.json" {
					modernHits.Add(1)
					tc.send(w)
					return
				}
				legacyHits.Add(1)
				_, _ = w.Write(bytes.Repeat(telegram, 2))
			}))
			defer s.Close()
			c := NewClient(s.URL, "test", 1)
			for range 2 {
				frames, err := c.FetchTelegrams(t.Context())
				if err != nil || len(frames) != 2 {
					t.Fatalf("got %d frames, error %v", len(frames), err)
				}
			}
			if modernHits.Load() != 1 || legacyHits.Load() != 2 {
				t.Fatalf("requests modern=%d legacy=%d", modernHits.Load(), legacyHits.Load())
			}
		})
	}
}

func TestFetchTelegramsCanceledBody(t *testing.T) {
	started := make(chan struct{})
	var legacyHits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/node_data.json" {
			legacyHits.Add(1)
			return
		}
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-started; cancel() }()
	_, err := NewClient(s.URL, "test", 1).FetchTelegrams(ctx)
	if !errors.Is(err, context.Canceled) || legacyHits.Load() != 0 {
		t.Fatalf("got error %v, legacy requests %d", err, legacyHits.Load())
	}
}

func TestFetchTelegramsStopsAtHTTPError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
			}))
			defer s.Close()
			_, err := NewClient(s.URL, "test", 1).FetchTelegrams(t.Context())
			if err == nil || requests.Load() != 1 {
				t.Fatalf("got error %v and %d requests", err, requests.Load())
			}
			if status != http.StatusInternalServerError {
				checkAccessError(t, err, status)
			}
		})
	}
}

func TestFetchMetricsSkipsInvalidHTTPBody(t *testing.T) {
	valid := `{"node_battery_voltage":3.05}`
	for _, tc := range []struct {
		name string
		send func(http.ResponseWriter)
	}{
		{"incomplete", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", strconv.Itoa(len(valid)+10))
			_, _ = io.WriteString(w, valid)
		}},
		{"oversized", func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, strings.Repeat("x", maxBridgeResponse+1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modernHits, legacyHits atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/node_metrics.json" {
					modernHits.Add(1)
					tc.send(w)
					return
				}
				legacyHits.Add(1)
				_, _ = io.WriteString(w, valid)
			}))
			defer s.Close()
			c := NewClient(s.URL, "test", 1)
			for range 2 {
				m, err := c.FetchMetrics(t.Context())
				if err != nil || m.BatteryVoltage == nil || *m.BatteryVoltage != 3.05 {
					t.Fatalf("got %+v, error %v", m, err)
				}
			}
			if modernHits.Load() != 1 || legacyHits.Load() != 2 {
				t.Fatalf("requests modern=%d legacy=%d", modernHits.Load(), legacyHits.Load())
			}
		})
	}
}

func checkAccessError(t *testing.T, err error, status int) {
	t.Helper()
	want := "HTTP " + strconv.Itoa(status) + " " + http.StatusText(status)
	if !errors.Is(err, ErrUnauthorized) || !IsPermanent(err) || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want permanent access error with %q", err, want)
	}
}

func TestFetchMetricsSkipsWrongNode(t *testing.T) {
	for _, wrong := range []string{
		`{"node":{"node_id":1,"temperature":35.5}}`,
		`{"node_status":{"node_id":1,"node_temperature":35.5}}`,
		`{"node_id":1,"node_temperature":35.5}`,
		`{"node_id":1,"node":{"node_id":2,"temperature":35.5}}`,
		`{"node":{"node_id":"n/a","temperature":35.5,"battery_voltage":"n/a"}}`,
	} {
		var modern, legacy atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("node_id") != "2" {
				t.Errorf("wrong query %v", r.URL)
			}
			if r.URL.Path == "/node_metrics.json" {
				modern.Add(1)
				_, _ = io.WriteString(w, wrong)
				return
			}
			legacy.Add(1)
			_, _ = io.WriteString(w, `{"node_status":{"node_id":2,"temperature":20.5}}`)
		}))
		t.Cleanup(s.Close)
		c := NewClient(s.URL, "test", 2)
		for range 2 {
			m, err := c.FetchMetrics(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			checkMeasurement(t, m.Temperature, 20.5)
		}
		if modern.Load() != 1 || legacy.Load() != 2 {
			t.Fatalf("response %s: modern=%d legacy=%d", wrong, modern.Load(), legacy.Load())
		}
	}
}

func TestOptionalMetricsSectionsAndAliases(t *testing.T) {
	m, err := parseMetrics([]byte(`{"node":{"node_id":2,"battery_voltage":"n/a","node_battery_voltage":3,"temperature":21},"ir":"n/a","hub":{"meter_corrupt_reading_count_recv":0}}`), 2)
	if err != nil {
		t.Fatal(err)
	}
	checkMeasurement(t, m.BatteryVoltage, 3)
	checkMeasurement(t, m.Temperature, 21)
	checkMeasurement(t, m.MeterCorruptCountRecv, 0)
	for _, section := range []string{"ir", "hub", "hub_attachments"} {
		body := fmt.Sprintf(`{"node":{"node_id":2,"battery_voltage":3},%q:"n/a"}`, section)
		m, err := parseMetrics([]byte(body), 2)
		if err == nil || m.MeterCorruptCountRecv != nil {
			t.Fatalf("invalid counter section %s: %+v, %v", body, m, err)
		}
		checkMeasurement(t, m.BatteryVoltage, 3)
	}
}

func TestFetchMetricsPrefersCleanLegacyOverMalformedMeasurement(t *testing.T) {
	var modern, legacy atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/node_metrics.json" {
			modern.Add(1)
			_, _ = io.WriteString(w, `{"node":{"node_id":2,"temperature":"n/a","battery_voltage":2.95}}`)
			return
		}
		legacy.Add(1)
		_, _ = io.WriteString(w, `{"node_status":{"node_id":2,"temperature":0,"battery_voltage":3}}`)
	}))
	defer s.Close()
	c := NewClient(s.URL, "test", 2)
	for range 2 {
		m, err := c.FetchMetrics(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		checkMeasurement(t, m.Temperature, 0)
		checkMeasurement(t, m.BatteryVoltage, 3)
	}
	if modern.Load() != 1 || legacy.Load() != 2 {
		t.Fatalf("requests modern=%d legacy=%d", modern.Load(), legacy.Load())
	}
}

func TestFetchMetricsRejectsPartialDataFromUnverifiedNode(t *testing.T) {
	for _, body := range []string{
		`{"node":{"node_id":1,"temperature":"n/a","battery_voltage":3},"ir":{"invalid_meter_readings_count":5}}`,
		`{"node":{"node_id":"unknown","battery_voltage":3},"ir":{"invalid_meter_readings_count":5}}`,
		`{"node":{"node_id":2,"temperature":"n/a"},"hub":{"battery_voltage":3}}`,
	} {
		m, err := parseMetrics([]byte(body), 2)
		if m != (Metrics{}) || err == nil {
			t.Errorf("accepted measurements from %s: %+v, %v", body, m, err)
		}
	}
}

func TestFetchMetricsReportsBothFailures(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/node_metrics.json" {
					w.Header().Set("Content-Length", "128")
					_, _ = io.WriteString(w, `{"node":`)
					return
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"node":{"node_id":1,"battery_voltage":3}}`)
			}))
			defer s.Close()
			m, err := NewClient(s.URL, "test", 1).FetchMetrics(t.Context())
			if m != (Metrics{}) {
				t.Fatalf("published measurements from HTTP %d: %+v", status, m)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "/node_metrics.json") || !strings.Contains(err.Error(), "/metrics.json") {
				t.Fatalf("expected both endpoint errors, got %v", err)
			}
			if status == http.StatusForbidden {
				checkAccessError(t, err, status)
			} else if !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing 404 cause in %v", err)
			}
		})
	}
}

func TestFetchNodeValidatesSelectedEntry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   string
		wantError bool
	}{
		{"unrelated malformed field", `[{"node_id":1,"available":"n/a"},{"available":false,"last_data_ms":3000,"node_id":2}]`, false},
		{"unrelated malformed identity", `[{"node_id":"n/a"},{"node_id":2,"available":false,"last_data_ms":3000}]`, false},
		{"invalid selected node", `[{"node_id":1,"available":true},{"available":"n/a","node_id":2}]`, true},
		{"missing selected node", `[{"available":true},{"node_id":1,"available":"n/a"}]`, true},
		{"single object without an ID", `{"available":false,"last_data_ms":3000}`, false},
		{"invalid singleton without an ID", `{"available":"n/a"}`, true},
		{"malformed JSON", `[{"node_id":2,"available":false},`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.payload) }))
			defer s.Close()
			n, err := NewClient(s.URL, "test", 2).FetchNode(t.Context())
			if tc.wantError {
				if err == nil {
					t.Fatalf("unexpected success: %+v", n)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkMeasurement(t, n.Available, false)
			checkMeasurement(t, n.LastDataMS, 3000)
		})
	}
}
