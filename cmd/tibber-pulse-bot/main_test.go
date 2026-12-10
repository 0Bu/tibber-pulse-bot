package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0Bu/tibber-pulse-bot/internal/output"
	"github.com/0Bu/tibber-pulse-bot/internal/pulse"
	"github.com/0Bu/tibber-pulse-bot/internal/sml"
	"github.com/coder/websocket"
)

type memorySink struct {
	readings [][]sml.Reading
}

func (s *memorySink) Publish(_ context.Context, r []sml.Reading) error {
	s.readings = append(s.readings, r)
	return nil
}

func (s *memorySink) Close() {}

func TestPollOnce(t *testing.T) {
	t.Run("fails when server returns 500", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "server error", http.StatusInternalServerError)
		}))
		defer ts.Close()

		client := pulse.NewClient(ts.URL, "pass", 1)
		sink := &memorySink{}

		err := pollOnce(context.Background(), client, sink)
		if err == nil {
			t.Fatal("want error from pollOnce when server errors, got nil")
		}
	})

	t.Run("fails when payload contains no readings", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-sml-data"))
		}))
		defer ts.Close()

		client := pulse.NewClient(ts.URL, "pass", 1)
		sink := &memorySink{}

		err := pollOnce(context.Background(), client, sink)
		if err == nil {
			t.Fatal("want error for empty SML readings, got nil")
		}
	})
}

func TestLogBridgeStdout(t *testing.T) {
	origOutput := log.Writer()
	defer log.SetOutput(origOutput)

	t.Run("formats wifiRSSI as n/a when status is nil", func(t *testing.T) {
		var buf bytes.Buffer
		log.SetOutput(&buf)

		u := output.BridgeUpdate{
			Metrics: pulse.Metrics{
				BatteryVoltage:        new(3.6),
				Temperature:           new(20.0),
				AvgRSSI:               new(-70.0),
				MeterCorruptCountRecv: new(1),
			},
			Node:   nil,
			Status: nil,
		}
		logBridgeStdout(u)

		logged := buf.String()
		if !strings.Contains(logged, "wifiRSSI=n/a") {
			t.Errorf("expected wifiRSSI=n/a, got: %s", logged)
		}
		if strings.Contains(logged, "wifiRSSI=0dBm") {
			t.Errorf("should not contain wifiRSSI=0dBm, got: %s", logged)
		}
	})

	t.Run("formats wifiRSSI with dBm when status is present", func(t *testing.T) {
		var buf bytes.Buffer
		log.SetOutput(&buf)

		st := pulse.Status{}
		st.WiFi.RSSI = new(-62)
		u := output.BridgeUpdate{
			Metrics: pulse.Metrics{
				BatteryVoltage:        new(3.6),
				Temperature:           new(20.0),
				AvgRSSI:               new(-70.0),
				MeterCorruptCountRecv: new(0),
			},
			Status: &st,
		}
		logBridgeStdout(u)

		logged := buf.String()
		if !strings.Contains(logged, "wifiRSSI=-62dBm") {
			t.Errorf("expected wifiRSSI=-62dBm, got: %s", logged)
		}
	})
}

func TestRunPushPermanentErrors(t *testing.T) {
	t.Run("terminates on HTTP 401 Unauthorized", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "http://")
		client := pulse.NewClient(host, "badpass", 1)
		sink := &memorySink{}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := runPush(ctx, client, sink, 1*time.Second, 100*time.Millisecond, false)
		if !errors.Is(err, pulse.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got: %v", err)
		}
	})

	t.Run("terminates on HTTP 404 Not Found", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "http://")
		client := pulse.NewClient(host, "pass", 1)
		sink := &memorySink{}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := runPush(ctx, client, sink, 1*time.Second, 100*time.Millisecond, false)
		if !errors.Is(err, pulse.ErrFirmwareNoWS) {
			t.Fatalf("expected ErrFirmwareNoWS, got: %v", err)
		}
	})
}

func TestRunPollPermanentErrors(t *testing.T) {
	t.Run("terminates on HTTP 401 Unauthorized", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "http://")
		client := pulse.NewClient(host, "badpass", 1)
		sink := &memorySink{}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		err := runPoll(ctx, client, sink, 50*time.Millisecond, nil)
		if !errors.Is(err, pulse.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got: %v", err)
		}
	})

	t.Run("terminates cleanly on context cancellation", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(100 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "http://")
		client := pulse.NewClient(host, "pass", 1)
		sink := &memorySink{}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()

		err := runPoll(ctx, client, sink, 50*time.Millisecond, nil)
		if err != nil {
			t.Fatalf("expected nil error on cancellation, got: %v", err)
		}
	})
}

func TestRunMetrics(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/metrics.json":
			_, _ = w.Write([]byte(`{
				"node_status": {"node_battery_voltage": 3.6, "node_temperature": 21.0, "node_avg_rssi": -68.0},
				"hub_attachments": {"meter_corrupt_reading_count_recv": 0}
			}`))
		case "/nodes.json":
			_, _ = w.Write([]byte(`[{"node_id": 1, "available": true, "last_data_ms": 1500}]`))
		case "/status.json":
			_, _ = w.Write([]byte(`{"wifi_status": {"rssi": -60}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client := pulse.NewClient(ts.URL, "pass", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	runMetrics(ctx, client, nil, 50*time.Millisecond)
}

func TestValidateConfig(t *testing.T) {
	valid := botConfig{
		pulseHost:         "192.168.1.50",
		pulsePassword:     "dummy-secret",
		pulseNode:         1,
		mode:              "push",
		interval:          10 * time.Second,
		idleTimeout:       60 * time.Second,
		reconnectDelay:    100 * time.Millisecond,
		metricsInterval:   60 * time.Second,
		haDiscovery:       false,
		haDiscoveryPrefix: "homeassistant",
		mqttHost:          "broker.local",
		mqttPort:          1883,
		mqttTopic:         "tibber/pulse",
		mqttClientID:      "tibber-pulse-bot",
	}

	t.Run("valid configuration passes", func(t *testing.T) {
		if err := validateConfig(valid); err != nil {
			t.Errorf("expected nil error, got: %v", err)
		}
	})

	t.Run("missing pulseHost fails", func(t *testing.T) {
		c := valid
		c.pulseHost = ""
		if err := validateConfig(c); err == nil {
			t.Error("want error for empty pulseHost")
		}
		c.pulseHost = "   "
		if err := validateConfig(c); err == nil {
			t.Error("want error for whitespace pulseHost")
		}
	})

	t.Run("missing pulsePassword fails", func(t *testing.T) {
		c := valid
		c.pulsePassword = ""
		if err := validateConfig(c); err == nil {
			t.Error("want error for empty pulsePassword")
		}
		c.pulsePassword = "   "
		if err := validateConfig(c); err == nil {
			t.Error("want error for whitespace pulsePassword")
		}
	})

	t.Run("invalid mode fails", func(t *testing.T) {
		c := valid
		c.mode = "invalid"
		if err := validateConfig(c); err == nil {
			t.Error("want error for invalid mode")
		}
	})

	t.Run("pulseNode < 1 fails", func(t *testing.T) {
		c := valid
		c.pulseNode = 0
		if err := validateConfig(c); err == nil {
			t.Error("want error for pulseNode < 1")
		}
	})

	t.Run("poll mode with non-positive interval fails", func(t *testing.T) {
		c := valid
		c.mode = "poll"
		c.interval = 0
		if err := validateConfig(c); err == nil {
			t.Error("want error for zero interval in poll mode")
		}
	})

	t.Run("push mode tolerates a non-positive interval", func(t *testing.T) {
		c := valid
		c.interval = 0
		if err := validateConfig(c); err != nil {
			t.Errorf("push mode only polls after a fallback, which uses fallbackSettings: %v", err)
		}
	})

	t.Run("negative idleTimeout fails", func(t *testing.T) {
		c := valid
		c.idleTimeout = -1 * time.Second
		if err := validateConfig(c); err == nil {
			t.Error("want error for negative idleTimeout")
		}
	})

	t.Run("non-positive reconnectDelay fails", func(t *testing.T) {
		c := valid
		c.reconnectDelay = 0
		if err := validateConfig(c); err == nil {
			t.Error("want error for zero reconnectDelay")
		}
	})

	t.Run("negative metricsInterval fails", func(t *testing.T) {
		c := valid
		c.metricsInterval = -1 * time.Second
		if err := validateConfig(c); err == nil {
			t.Error("want error for negative metricsInterval")
		}
	})

	t.Run("empty haDiscoveryPrefix when discovery enabled fails", func(t *testing.T) {
		c := valid
		c.haDiscovery = true
		c.haDiscoveryPrefix = "   "
		if err := validateConfig(c); err == nil {
			t.Error("want error for empty haDiscoveryPrefix with discovery enabled")
		}
	})

	t.Run("invalid mqttPort fails", func(t *testing.T) {
		c := valid
		c.mqttPort = 0
		if err := validateConfig(c); err == nil {
			t.Error("want error for mqttPort = 0")
		}
		c.mqttPort = 70000
		if err := validateConfig(c); err == nil {
			t.Error("want error for mqttPort = 70000")
		}
	})

	t.Run("empty mqttTopic when mqttHost is set fails", func(t *testing.T) {
		c := valid
		c.mqttTopic = "   "
		if err := validateConfig(c); err == nil {
			t.Error("want error for empty mqttTopic when mqttHost is set")
		}
	})

	t.Run("MQTT publish prefixes", func(t *testing.T) {
		for _, tc := range []struct {
			state, discovery string
			wantErrorFlag    string
		}{
			{"site/+/meter", "homeassistant", "--mqtt-topic"},
			{"sensor#1", "homeassistant", "--mqtt-topic"},
			{"meters", "homeassistant/#", "--ha-discovery-prefix"},
			{"meters", "home+assistant", "--ha-discovery-prefix"},
			{"meters", "/", "--ha-discovery-prefix"},
			{"meters", "///", "--ha-discovery-prefix"},
			{"/", "homeassistant/", ""},
			{"///", "/building//homeassistant///", ""},
			{"/Caf\u00e9 2: north//meter /", "/Home: \u96fb\u529b/ ", ""},
		} {
			c := valid
			c.haDiscovery = true
			c.mqttTopic, c.haDiscoveryPrefix = tc.state, tc.discovery
			err := validateConfig(c)
			if tc.wantErrorFlag == "" {
				if err != nil {
					t.Errorf("state %q, discovery %q: %v", tc.state, tc.discovery, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErrorFlag) {
				t.Errorf("state %q, discovery %q: want error for %s, got %v", tc.state, tc.discovery, tc.wantErrorFlag, err)
			}
		}
	})

	t.Run("unused MQTT prefixes", func(t *testing.T) {
		c := valid
		c.haDiscoveryPrefix = "#"
		if err := validateConfig(c); err != nil {
			t.Errorf("discovery is disabled: %v", err)
		}
		c.mqttHost = ""
		c.mqttTopic = "+"
		if err := validateConfig(c); err != nil {
			t.Errorf("stdout output: %v", err)
		}
	})

	t.Run("empty mqttClientID when mqttHost is set fails", func(t *testing.T) {
		c := valid
		c.mqttClientID = ""
		if err := validateConfig(c); err == nil {
			t.Error("want error for empty mqttClientID when mqttHost is set")
		}
		c.mqttClientID = "   "
		if err := validateConfig(c); err == nil {
			t.Error("want error for whitespace mqttClientID when mqttHost is set")
		}
	})
}

func TestCalculateExpiration(t *testing.T) {
	tests := []struct {
		name            string
		expireAfter     int
		mode            string
		pollInterval    time.Duration
		metricsInterval time.Duration
		wantReadings    int
		wantDiag        int
	}{
		{
			name:            "push mode auto",
			expireAfter:     0,
			mode:            "push",
			pollInterval:    10 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    30,
			wantDiag:        180,
		},
		{
			name:            "poll mode auto short interval",
			expireAfter:     0,
			mode:            "poll",
			pollInterval:    5 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    30, // max(30, 3*5) = 30
			wantDiag:        180,
		},
		{
			name:            "poll mode auto long interval",
			expireAfter:     0,
			mode:            "poll",
			pollInterval:    20 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    60, // 3*20 = 60
			wantDiag:        180,
		},
		{
			name:            "poll mode slow interval",
			expireAfter:     0,
			mode:            "poll",
			pollInterval:    60 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    180,
			wantDiag:        180,
		},
		{
			name:            "explicit positive expireAfter",
			expireAfter:     45,
			mode:            "push",
			pollInterval:    10 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    45,
			wantDiag:        180,
		},
		{
			name:            "explicit expireAfter larger than diagnostics",
			expireAfter:     300,
			mode:            "push",
			pollInterval:    10 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    300,
			wantDiag:        300,
		},
		{
			name:            "disabled negative expireAfter",
			expireAfter:     -1,
			mode:            "push",
			pollInterval:    10 * time.Second,
			metricsInterval: 60 * time.Second,
			wantReadings:    0,
			wantDiag:        0,
		},
		{
			name:            "metricsInterval disabled",
			expireAfter:     0,
			mode:            "push",
			pollInterval:    10 * time.Second,
			metricsInterval: 0,
			wantReadings:    30,
			wantDiag:        0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotR, gotD := calculateExpiration(tt.expireAfter, tt.mode, tt.pollInterval, tt.metricsInterval)
			if gotR != tt.wantReadings {
				t.Errorf("readingsExpire = %d, want %d", gotR, tt.wantReadings)
			}
			if gotD != tt.wantDiag {
				t.Errorf("diagExpire = %d, want %d", gotD, tt.wantDiag)
			}
		})
	}
}

// TestMainSubprocess runs main() with the arguments in $TPB_MAIN_ARGS; it is
// only meaningful when started by runMain.
func TestMainSubprocess(t *testing.T) {
	args, ok := os.LookupEnv("TPB_MAIN_ARGS")
	if !ok {
		t.Skip("helper for runMain")
	}
	os.Args = append([]string{"tibber-pulse-bot"}, strings.Split(args, "\n")...)
	main()
}

// runMain re-executes the test binary so main() can exit without ending the
// test run. Only env is passed, so no developer bridge or broker is reached.
func runMain(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainSubprocess$")
	cmd.Env = append([]string{"TPB_MAIN_ARGS=" + strings.Join(args, "\n")}, env...)
	if dir, ok := os.LookupEnv("GOCOVERDIR"); ok {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	if err != nil {
		t.Fatalf("run main: %v", err)
	}
	return string(out), 0
}

func TestPulsePasswordFlag(t *testing.T) {
	env := []string{"TIBBER_PULSE_PASSWORD=dummy-9char"}

	t.Run("usage on parse error does not echo the env password", func(t *testing.T) {
		out, code := runMain(t, env, "--no-such-flag")
		if code != 2 || !strings.Contains(out, "-pulse-password") {
			t.Fatalf("want flag usage and exit 2, got exit %d:\n%s", code, out)
		}
		if strings.Contains(out, "dummy-9char") {
			t.Fatalf("usage output echoes $TIBBER_PULSE_PASSWORD:\n%s", out)
		}
	})

	t.Run("env password is used when the flag is absent", func(t *testing.T) {
		out, code := runMain(t, env, "--pulse-host=192.0.2.1", "--mode=bogus")
		if code != 1 || !strings.Contains(out, "--mode must be") {
			t.Fatalf("want the --mode error after the password check passed, got exit %d:\n%s", code, out)
		}
	})

	t.Run("explicit empty flag overrides the env password", func(t *testing.T) {
		out, code := runMain(t, env, "--pulse-host=192.0.2.1", "--pulse-password=")
		if code != 1 || !strings.Contains(out, "--pulse-password (or $TIBBER_PULSE_PASSWORD) is required") {
			t.Fatalf("want the missing-password error, got exit %d:\n%s", code, out)
		}
	})
}

func TestFallbackSettings(t *testing.T) {
	tests := []struct {
		name                  string
		expireAfter           int
		interval              time.Duration
		wantInterval          time.Duration
		wantReadings, wantDia int
	}{
		{"zero interval polls at the default", 0, 0, defaultPollInterval, 30, 180},
		{"negative interval polls at the default", 0, -time.Second, defaultPollInterval, 30, 180},
		{"slow poll widens readings and diagnostics", 0, 120 * time.Second, 120 * time.Second, 360, 360},
		{"explicit expiry is kept", 45, 120 * time.Second, 120 * time.Second, 45, 180},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotI, gotR, gotD := fallbackSettings(tt.expireAfter, tt.interval, 60*time.Second)
			if gotI != tt.wantInterval || gotR != tt.wantReadings || gotD != tt.wantDia {
				t.Errorf("fallbackSettings = (%s, %d, %d), want (%s, %d, %d)",
					gotI, gotR, gotD, tt.wantInterval, tt.wantReadings, tt.wantDia)
			}
		})
	}
}

func sampleTelegram(t *testing.T) []byte {
	t.Helper()
	payload, err := os.ReadFile("../../internal/sml/testdata/power-minus-one.sml")
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestPollPublishesEachTelegram(t *testing.T) {
	payload := bytes.Repeat(sampleTelegram(t), 2)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer ts.Close()
	sink := &memorySink{}
	if err := pollOnce(context.Background(), pulse.NewClient(ts.URL, "pass", 1), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.readings) != 2 {
		t.Fatalf("got %d publications for two telegrams", len(sink.readings))
	}
}

func TestPushFallsBackOnlyWithUsablePollingData(t *testing.T) {
	payload := sampleTelegram(t)
	const idle = 120 * time.Millisecond
	for _, scenario := range []string{"status traffic", "peer closes", "stalled handshake", "valid push then silence", "invalid HTTP payload"} {
		t.Run(scenario, func(t *testing.T) {
			var polls atomic.Int32
			var resumed atomic.Bool
			var sent atomic.Bool
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/ws" {
					polls.Add(1)
					if scenario == "invalid HTTP payload" {
						_, _ = w.Write([]byte("successful HTTP, invalid SML"))
					} else {
						_, _ = w.Write(payload)
					}
					return
				}
				if scenario == "stalled handshake" {
					<-r.Context().Done()
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				switch scenario {
				case "peer closes":
					return
				case "valid push then silence":
					if sent.CompareAndSwap(false, true) {
						body := append([]byte("<topic:test/sml>"), bytes.Repeat(payload, 2)...)
						if err := conn.Write(r.Context(), websocket.MessageBinary, body); err != nil {
							return
						}
					}
				case "invalid HTTP payload":
					// Cancellation after the failed probe proves acquisition
					// returned to WS rather than committing to poll.
					if polls.Load() > 0 {
						resumed.Store(true)
						cancel()
						return
					}
				}
				for {
					if err := conn.Write(r.Context(), websocket.MessageBinary, []byte("<topic:status>healthy")); err != nil {
						return
					}
					select {
					case <-ctx.Done():
						return
					case <-time.After(5 * time.Millisecond):
					}
				}
			}))
			defer ts.Close()
			sink := &memorySink{}
			client := pulse.NewClient(ts.URL, "pass", 1)
			firstPoll, err := runPush(ctx, client, sink, idle, 20*time.Millisecond, false)
			cancel()
			if polls.Load() == 0 {
				t.Fatal("no HTTP probe")
			}
			if scenario == "invalid HTTP payload" {
				if err != nil || len(firstPoll) > 0 || !resumed.Load() {
					t.Fatalf("expected WS to resume after invalid HTTP data, got %d frames, error %v", len(firstPoll), err)
				}
				return
			}
			if !errors.Is(err, errFallbackToPoll) || len(firstPoll) != 1 {
				t.Fatalf("expected fallback with the first HTTP telegram, got %d and %v", len(firstPoll), err)
			}
			if scenario == "valid push then silence" && len(sink.readings) != 2 {
				t.Fatalf("got %d publications for two WS telegrams", len(sink.readings))
			}
		})
	}
}

func TestPollUsesProbeBatchWithoutRefetch(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	sink := &memorySink{}
	first := [][]sml.Reading{{{Name: "power_total", Value: 18}}}
	err := runPoll(ctx, pulse.NewClient(ts.URL, "pass", 1), sink, time.Hour, first)
	if err != nil || len(sink.readings) != 1 || requests.Load() != 0 {
		t.Fatalf("first batch: %d publications, %d refetches, error %v", len(sink.readings), requests.Load(), err)
	}
}

func TestPartialDiagnostics(t *testing.T) {
	origOutput := log.Writer()
	defer log.SetOutput(origOutput)
	const missingMetrics = "V=n/a T=n/a meterRSSI=n/a "
	for _, tc := range []struct {
		name, metrics, node, status, want string
	}{
		{"both remaining sources", "", `{"available":false,"last_data_ms":0}`, `{"wifi_status":{"rssi":0}}`, missingMetrics + "wifiRSSI=0dBm corrupt=n/a available=no lastData=0s"},
		{"node only", "", `{"available":true}`, "", missingMetrics + "wifiRSSI=n/a corrupt=n/a available=yes lastData=n/a"},
		{"status only", "", "", `{"wifi_status":{"rssi":-53}}`, missingMetrics + "wifiRSSI=-53dBm corrupt=n/a available=n/a lastData=n/a"},
		{"no observed fields", "", `{}`, `{}`, ""},
		{"partial metrics alone", `{"node":{"node_id":1,"temperature":"n/a","battery_voltage":2.95,"avg_rssi":-71},"ir":{"invalid_meter_readings_count":0}}`, "", "", "V=2.950V T=n/a meterRSSI=-71dBm wifiRSSI=n/a corrupt=0 available=n/a lastData=n/a"},
		{"partial node from array", "", `[{"node_id":1,"available":false,"last_data_ms":"n/a"}]`, "", missingMetrics + "wifiRSSI=n/a corrupt=n/a available=no lastData=n/a"},
		{"partial legacy singleton", "", `{"available":"n/a","last_data_ms":0,"eui":3}`, "", missingMetrics + "wifiRSSI=n/a corrupt=n/a available=n/a lastData=0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/node_metrics.json" && tc.metrics != "":
					_, _ = w.Write([]byte(tc.metrics))
				case r.URL.Path == "/nodes.json" && tc.node != "":
					_, _ = w.Write([]byte(tc.node))
				case r.URL.Path == "/status.json" && tc.status != "":
					_, _ = w.Write([]byte(tc.status))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			var buf bytes.Buffer
			log.SetOutput(&buf)
			pollDiagnostics(context.Background(), pulse.NewClient(ts.URL, "pass", 1), nil)
			if tc.want == "" {
				if strings.Contains(buf.String(), "bridge: V=") {
					t.Fatalf("published an empty update: %s", buf.String())
				}
			} else if !strings.Contains(buf.String(), "bridge: "+tc.want) {
				t.Fatalf("unexpected diagnostics: %s", buf.String())
			}
		})
	}
}
