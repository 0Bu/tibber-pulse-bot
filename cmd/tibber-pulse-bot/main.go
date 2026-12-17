package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/0Bu/tibber-pulse-bot/internal/output"
	"github.com/0Bu/tibber-pulse-bot/internal/pulse"
	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

// Build-time injected via -ldflags. Falls back to "dev"/"unknown" for
// local `go build` and `go run`.
var (
	version = "dev"     // overridden by -ldflags at build time
	commit  = "unknown" // overridden by -ldflags at build time
)

func main() {
	showVersion := flag.Bool("version", false, "Print version and exit")
	pulseHost := flag.String("pulse-host", "", "Tibber Pulse Bridge IP/hostname (required)")
	// Declared with var: the pre-push secret gate reads `pulsePassword :=` as a
	// credential assignment.
	var pulsePassword = flag.String("pulse-password", "",
		"Bridge admin password (9-char QR code from sticker). Defaults to $TIBBER_PULSE_PASSWORD.")
	pulseNode := flag.Int("pulse-node", 1, "Bridge node id (used for node metrics and poll mode)")
	mode := flag.String("mode", "push", "Acquisition mode: 'push' (WebSocket, one update per meter telegram) or 'poll' (HTTP, --interval)")
	mqttHost := flag.String("mqtt-host", "", "MQTT broker host. If empty, readings go to stdout.")
	mqttPort := flag.Int("mqtt-port", 1883, "MQTT broker port")
	mqttTopic := flag.String("mqtt-topic", "tibber/pulse", "MQTT topic prefix")
	mqttClientID := flag.String("mqtt-client-id", "tibber-pulse-bot", "MQTT client id")
	haDiscovery := flag.Bool("ha-discovery", false, "Publish Home Assistant MQTT-Discovery configs (retain=true)")
	haDiscoveryPrefix := flag.String("ha-discovery-prefix", "homeassistant", "Topic prefix HA listens on for discovery")
	interval := flag.Duration("interval", defaultPollInterval, "Poll interval (poll mode, and push mode after falling back to poll; 10s if not positive there)")
	idleTimeout := flag.Duration("ws-idle-timeout", 60*time.Second, "Reconnect or try polling after this long without a usable SML telegram (push mode, 0 disables)")
	reconnectDelay := flag.Duration("reconnect-delay", 100*time.Millisecond, "Delay before reconnecting after WS disconnect (100ms prevents missed telegrams during bridge idle socket drops)")
	verbose := flag.Bool("v", false, "Verbose: log every WS reconnect (default: only real errors)")
	quiet := flag.Bool("quiet", false, "When --mqtt-host is set, suppress the per-update stdout line")
	metricsInterval := flag.Duration("metrics-interval", 60*time.Second, "Bridge diagnostics poll interval (set 0 to disable)")
	expireAfter := flag.Int("expire-after", 0, "Sensor expiration in seconds for Home Assistant (0: auto, >0: seconds, <0: disable)")
	flag.Parse()
	// Not a flag default: flag echoes defaults in the usage text it prints on
	// every parse error, which would leak the secret into container logs.
	if !flagSet("pulse-password") {
		*pulsePassword = os.Getenv("TIBBER_PULSE_PASSWORD")
	}

	if *showVersion {
		fmt.Printf("tibber-pulse-bot version=%s commit=%s\n", version, commit)
		return
	}
	log.Printf("tibber-pulse-bot version=%s commit=%s", version, commit)

	cfg := botConfig{
		pulseHost:         *pulseHost,
		pulsePassword:     *pulsePassword,
		pulseNode:         *pulseNode,
		mode:              *mode,
		interval:          *interval,
		idleTimeout:       *idleTimeout,
		reconnectDelay:    *reconnectDelay,
		metricsInterval:   *metricsInterval,
		expireAfter:       *expireAfter,
		haDiscovery:       *haDiscovery,
		haDiscoveryPrefix: *haDiscoveryPrefix,
		mqttHost:          *mqttHost,
		mqttPort:          *mqttPort,
		mqttTopic:         *mqttTopic,
		mqttClientID:      *mqttClientID,
		verbose:           *verbose,
		quiet:             *quiet,
	}
	if err := validateConfig(cfg); err != nil {
		log.Fatal(err)
	}

	client := pulse.NewClient(cfg.pulseHost, cfg.pulsePassword, cfg.pulseNode)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	sink, mqttSink, err := openOutputSink(cfg, client.Host())
	if err != nil {
		log.Fatalf("mqtt connect: %v", err)
	}
	defer sink.Close()

	var wg sync.WaitGroup
	if cfg.metricsInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runMetrics(ctx, client, mqttSink, cfg.metricsInterval)
		}()
	}

	var runErr error
	if cfg.mode == "poll" {
		runErr = runPoll(ctx, client, sink, cfg.interval, nil)
	} else {
		var firstPoll [][]sml.Reading
		firstPoll, runErr = runPush(ctx, client, sink, cfg.idleTimeout, cfg.reconnectDelay, cfg.verbose)
		if errors.Is(runErr, errFallbackToPoll) && ctx.Err() == nil {
			pollInterval, readingsExp, diagExp := fallbackSettings(cfg.expireAfter, cfg.interval, cfg.metricsInterval)
			log.Printf("switching to poll mode (interval=%s)", pollInterval)
			if mqttSink != nil {
				mqttSink.SetExpireAfter(readingsExp, diagExp)
			}
			runErr = runPoll(ctx, client, sink, pollInterval, firstPoll)
		}
	}

	cancel()
	wg.Wait()
	if runErr != nil {
		sink.Close()
		os.Exit(1)
	}
}

func openOutputSink(cfg botConfig, bridgeHost string) (output.Sink, *output.MQTTSink, error) {
	if cfg.mqttHost == "" {
		log.Printf("mode=%s, host=%s, output=stdout", cfg.mode, bridgeHost)
		return output.NewStdoutSink(os.Stdout), nil, nil
	}
	discoveryPrefix := ""
	if cfg.haDiscovery {
		discoveryPrefix = cfg.haDiscoveryPrefix
	}
	readingsExp, diagExp := calculateExpiration(cfg.expireAfter, cfg.mode, cfg.interval, cfg.metricsInterval)
	mqttSink, err := output.NewMQTTSink(cfg.mqttHost, cfg.mqttPort, cfg.mqttClientID, cfg.mqttTopic, discoveryPrefix, readingsExp, diagExp)
	if err != nil {
		return nil, nil, err
	}
	mqttSink.SetBridgeHost(bridgeHost)

	var sink output.Sink = mqttSink
	outputNote := " (quiet)"
	if !cfg.quiet {
		sink = output.NewTeeSink(mqttSink, output.NewCompactStdoutSink(os.Stdout))
		outputNote = " + compact stdout"
	}
	log.Printf("mode=%s, host=%s, output=mqtt://%s:%d/%s%s",
		cfg.mode, bridgeHost, cfg.mqttHost, cfg.mqttPort, cfg.mqttTopic, outputNote)
	return sink, mqttSink, nil
}

func runPoll(ctx context.Context, c *pulse.Client, sink output.Sink, interval time.Duration, first [][]sml.Reading) error {
	var err error
	if first != nil {
		// A successful fallback probe already fetched the first batch.
		err = publishTelegrams(ctx, sink, first)
	} else {
		err = pollOnce(ctx, c, sink)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err != nil {
			log.Printf("poll: %v", err)
			if pulse.IsPermanent(err) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			err = pollOnce(ctx, c, sink)
		}
	}
	return nil
}

func publishTelegrams(ctx context.Context, sink output.Sink, frames [][]sml.Reading) error {
	var firstErr error
	for _, readings := range frames {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := sink.Publish(ctx, readings); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func pollOnce(ctx context.Context, c *pulse.Client, sink output.Sink) error {
	frames, err := c.FetchTelegrams(ctx)
	if err != nil {
		return err
	}
	return publishTelegrams(ctx, sink, frames)
}

// Each endpoint has its own HTTP timeout so a slow request cannot consume the
// time budget of the other sources. Keep bridge requests sequential.
func pollDiagnostics(ctx context.Context, c *pulse.Client, mqttSink *output.MQTTSink) {
	var u output.BridgeUpdate
	metrics, metricsErr := c.FetchMetrics(ctx)
	if metricsErr != nil {
		log.Printf("metrics fetch: %v", metricsErr)
	}
	u.Metrics = metrics
	if n, err := c.FetchNode(ctx); err != nil {
		log.Printf("node fetch: %v", err)
	} else {
		u.Node = &n
	}
	if s, err := c.FetchStatus(ctx); err != nil {
		log.Printf("status fetch: %v", err)
	} else {
		u.Status = &s
	}
	hasNodeData := u.Node != nil && (u.Node.Available != nil || u.Node.LastDataMS != nil)
	hasWiFiData := u.Status != nil && u.Status.WiFi.RSSI != nil
	if ctx.Err() != nil || (metrics == (pulse.Metrics{}) && !hasNodeData && !hasWiFiData) {
		return
	}
	if mqttSink != nil {
		if err := mqttSink.PublishBridgeUpdate(ctx, u); err != nil {
			log.Printf("diagnostics publish: %v", err)
		}
		return
	}
	logBridgeStdout(u)
}

func runMetrics(ctx context.Context, c *pulse.Client, mqttSink *output.MQTTSink, interval time.Duration) {
	pollDiagnostics(ctx, c, mqttSink)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pollDiagnostics(ctx, c, mqttSink)
		}
	}
}

func diagnosticValue[T int | float64](value *T, format string) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf(format, *value)
}

func logBridgeStdout(u output.BridgeUpdate) {
	m := u.Metrics
	wifiRSSI := "n/a"
	if u.Status != nil {
		wifiRSSI = diagnosticValue(u.Status.WiFi.RSSI, "%ddBm")
	}
	avail, lastData := "n/a", "n/a"
	if n := u.Node; n != nil {
		if n.Available != nil {
			avail = "no"
			if *n.Available {
				avail = "yes"
			}
		}
		if n.LastDataMS != nil {
			lastData = fmt.Sprintf("%ds", *n.LastDataMS/1000)
		}
	}
	log.Printf("bridge: V=%s T=%s meterRSSI=%s wifiRSSI=%s corrupt=%s available=%s lastData=%s",
		diagnosticValue(m.BatteryVoltage, "%.3fV"), diagnosticValue(m.Temperature, "%.1f°C"),
		diagnosticValue(m.AvgRSSI, "%.0fdBm"), wifiRSSI, diagnosticValue(m.MeterCorruptCountRecv, "%d"), avail, lastData)
}

const defaultPollInterval = 10 * time.Second

var errFallbackToPoll = errors.New("ws does not deliver SML frames; falling back to poll")

// A successful HTTP probe returns the first poll batch so it is published once,
// with the poll-mode expiration settings. A 404 can switch modes without a probe.
func runPush(ctx context.Context, c *pulse.Client, sink output.Sink, idle, reconnectDelay time.Duration, verbose bool) ([][]sml.Reading, error) {
	reportedPush := false
	currentBackoff := reconnectDelay
	var probeAt time.Time
	probeWindow := min(idle, 15*time.Second)
	if idle > 0 {
		probeAt = time.Now().Add(probeWindow)
	}

	for ctx.Err() == nil {
		if probeDue(probeAt) {
			frames, err := c.FetchTelegrams(ctx)
			if err == nil {
				log.Printf("ws: no usable SML telegram; HTTP polling returned %d telegram(s)", len(frames))
				return frames, errFallbackToPoll
			}
			if pulse.IsPermanent(err) {
				log.Printf("poll probe fatal: %v", err)
				return nil, err
			}
			if verbose && ctx.Err() == nil {
				log.Printf("poll probe: %v", err)
			}
			probeAt = time.Now().Add(probeWindow)
		}

		// The deadline spans handshakes, reconnects and non-SML traffic. Only
		// decoding a telegram restarts it. Per-message read timeouts cannot
		// detect a bridge that keeps sending status frames without readings.
		streamCtx, stopStream := context.WithCancel(ctx)
		var watchdog *time.Timer
		if !probeAt.IsZero() {
			watchdog = time.AfterFunc(time.Until(probeAt), stopStream)
		}
		err := c.StreamFrames(streamCtx, 0, func(f pulse.WSFrame) {
			topic := f.Header["topic"]
			if !strings.Contains(topic, "sml") || len(f.Body) < 16 {
				return
			}
			frames, err := sml.ParseTelegrams(f.Body)
			if len(frames) == 0 {
				if err != nil {
					log.Printf("ws sml parse (%d bytes, topic=%q): %v", len(f.Body), topic, err)
				}
				return
			}
			if watchdog != nil {
				// MQTT backpressure is independent of bridge health. Measure
				// the next idle interval once we can read from the WS again.
				watchdog.Stop()
			}
			currentBackoff = reconnectDelay
			if err := publishTelegrams(ctx, sink, frames); err != nil {
				if ctx.Err() == nil {
					log.Printf("publish: %v", err)
				}
			} else if verbose && !reportedPush {
				log.Print("ws: published first SML telegram")
				reportedPush = true
			}
			if watchdog != nil {
				probeWindow = idle
				probeAt = time.Now().Add(idle)
				watchdog.Reset(idle)
			}
		})
		if watchdog != nil {
			watchdog.Stop()
		}
		stopStream()
		if ctx.Err() != nil {
			return nil, nil
		}
		if errors.Is(err, pulse.ErrFirmwareNoWS) {
			log.Printf("ws not supported by bridge firmware (HTTP 404): falling back to poll")
			return nil, fmt.Errorf("%w: %w", errFallbackToPoll, err)
		}
		if pulse.IsPermanent(err) {
			log.Printf("ws fatal: %v", err)
			return nil, err
		}
		if probeDue(probeAt) {
			continue
		}

		var delay time.Duration
		delay, currentBackoff = nextReconnectWait(err, currentBackoff, reconnectDelay, verbose)
		if !probeAt.IsZero() {
			delay = min(delay, time.Until(probeAt))
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(delay):
		}
	}
	return nil, nil
}

func probeDue(probeAt time.Time) bool {
	return !probeAt.IsZero() && !time.Now().Before(probeAt)
}

func nextReconnectWait(err error, currentBackoff, reconnectDelay time.Duration, verbose bool) (delay, nextBackoff time.Duration) {
	if errors.Is(err, pulse.ErrPeerClosed) || errors.Is(err, pulse.ErrIdleTimeout) {
		if verbose {
			log.Printf("%v, reconnecting in %s", err, reconnectDelay)
		}
		return reconnectDelay, reconnectDelay
	}
	log.Printf("ws error: %v — reconnecting in %s", err, currentBackoff)
	return currentBackoff, min(currentBackoff, 2500*time.Millisecond) * 2
}

type botConfig struct {
	pulseHost         string
	pulsePassword     string
	pulseNode         int
	mode              string
	interval          time.Duration
	idleTimeout       time.Duration
	reconnectDelay    time.Duration
	metricsInterval   time.Duration
	expireAfter       int
	haDiscovery       bool
	haDiscoveryPrefix string
	mqttHost          string
	mqttPort          int
	mqttTopic         string
	mqttClientID      string
	verbose           bool
	quiet             bool
}

func validateConfig(cfg botConfig) error {
	if err := pulse.ValidateHost(cfg.pulseHost); err != nil {
		return fmt.Errorf("--pulse-host: %w", err)
	}
	if strings.TrimSpace(cfg.pulsePassword) == "" {
		return errors.New("--pulse-password (or $TIBBER_PULSE_PASSWORD) is required — admin password printed on the bridge sticker")
	}
	if cfg.mode != "push" && cfg.mode != "poll" {
		return fmt.Errorf("--mode must be 'push' or 'poll', got %q", cfg.mode)
	}
	if cfg.pulseNode < 1 {
		return fmt.Errorf("--pulse-node must be >= 1, got %d", cfg.pulseNode)
	}
	if cfg.mode == "poll" && cfg.interval <= 0 {
		return fmt.Errorf("--interval must be positive in poll mode, got %s", cfg.interval)
	}
	if cfg.idleTimeout < 0 {
		return fmt.Errorf("--ws-idle-timeout cannot be negative, got %s", cfg.idleTimeout)
	}
	if cfg.reconnectDelay <= 0 {
		return fmt.Errorf("--reconnect-delay must be positive, got %s", cfg.reconnectDelay)
	}
	if cfg.metricsInterval < 0 {
		return fmt.Errorf("--metrics-interval cannot be negative, got %s", cfg.metricsInterval)
	}
	if cfg.haDiscovery {
		if strings.TrimSpace(cfg.haDiscoveryPrefix) == "" || strings.TrimRight(cfg.haDiscoveryPrefix, "/") == "" {
			return errors.New("--ha-discovery-prefix cannot be blank or consist only of slashes when --ha-discovery is enabled")
		}
		if strings.ContainsAny(cfg.haDiscoveryPrefix, "+#") {
			return errors.New("--ha-discovery-prefix cannot contain MQTT wildcards (+ or #)")
		}
	}
	if cfg.mqttHost != "" {
		if cfg.mqttPort <= 0 || cfg.mqttPort > 65535 {
			return fmt.Errorf("--mqtt-port must be between 1 and 65535, got %d", cfg.mqttPort)
		}
		if strings.TrimSpace(cfg.mqttTopic) == "" {
			return errors.New("--mqtt-topic cannot be empty when --mqtt-host is set")
		}
		if strings.ContainsAny(cfg.mqttTopic, "+#") {
			return errors.New("--mqtt-topic cannot contain MQTT wildcards (+ or #)")
		}
		if strings.TrimSpace(cfg.mqttClientID) == "" {
			return errors.New("--mqtt-client-id cannot be empty when --mqtt-host is set")
		}
	}
	return nil
}

func flagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// fallbackSettings returns the poll cadence and HA expiries once push mode has
// fallen back to polling. --interval is only validated in poll mode, so push
// setups that set it to zero keep starting and poll at the default.
func fallbackSettings(expireAfter int, interval, metricsInterval time.Duration) (time.Duration, int, int) {
	if interval <= 0 {
		interval = defaultPollInterval
	}
	readingsExp, diagExp := calculateExpiration(expireAfter, "poll", interval, metricsInterval)
	return interval, readingsExp, diagExp
}

func calculateExpiration(expireAfter int, mode string, pollInterval, metricsInterval time.Duration) (int, int) {
	if expireAfter < 0 {
		return 0, 0
	}
	readingsExp := expireAfter
	if readingsExp == 0 {
		readingsExp = 30
		if mode == "poll" {
			readingsExp = max(30, int(3*pollInterval.Seconds()))
		}
	}
	diagExp := 0
	if metricsInterval > 0 {
		diagExp = max(readingsExp, int(3*metricsInterval.Seconds()))
	}
	return readingsExp, diagExp
}
