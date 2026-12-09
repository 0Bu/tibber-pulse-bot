package pulse

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Metrics is the parsed JSON from /node_metrics.json?node_id=N or /metrics.json?node_id=N.
//
// Only fields used by the reduced diagnostics document are decoded. Unknown
// JSON fields are intentionally ignored instead of becoming MQTT/HA noise.
type Metrics struct {
	BatteryVoltage        *float64 `json:"node_battery_voltage,omitempty"`
	Temperature           *float64 `json:"node_temperature,omitempty"`
	AvgRSSI               *float64 `json:"node_avg_rssi,omitempty"`
	MeterCorruptCountRecv *int     `json:"meter_corrupt_reading_count_recv,omitempty"`
}

// Firmware uses both prefixed and unprefixed names for the node measurements.
type wireMetrics struct {
	Metrics
	Voltage *float64 `json:"battery_voltage"`
	Temp    *float64 `json:"temperature"`
	RSSI    *float64 `json:"avg_rssi"`
}

type metricsEnvelope struct {
	wireMetrics
	NodeStatus *wireMetrics `json:"node_status"`
	Node       *wireMetrics `json:"node"`
	IR         *struct {
		InvalidMeterReadingsCount *int `json:"invalid_meter_readings_count"`
	} `json:"ir"`
	Hub            *counterSection `json:"hub"`
	HubAttachments *counterSection `json:"hub_attachments"`
}

type counterSection struct {
	Count *int `json:"meter_corrupt_reading_count_recv"`
}

func parseMetrics(body []byte) (Metrics, error) {
	var env metricsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Metrics{}, fmt.Errorf("metrics decode: %w", err)
	}
	node := cmp.Or(env.Node, env.NodeStatus, &env.wireMetrics)
	m := Metrics{
		BatteryVoltage:        cmp.Or(node.Voltage, node.BatteryVoltage),
		Temperature:           cmp.Or(node.Temp, node.Temperature),
		AvgRSSI:               cmp.Or(node.RSSI, node.AvgRSSI),
		MeterCorruptCountRecv: node.MeterCorruptCountRecv,
	}
	// HA exposes a cumulative count. A hub's interval delta cannot supply it.
	if env.IR != nil && env.IR.InvalidMeterReadingsCount != nil {
		m.MeterCorruptCountRecv = env.IR.InvalidMeterReadingsCount
	} else if c := cmp.Or(env.Hub, env.HubAttachments); c != nil && c.Count != nil {
		m.MeterCorruptCountRecv = c.Count
	}
	if m == (Metrics{}) {
		return Metrics{}, errors.New("metrics response contains no supported measurements")
	}
	return m, nil
}

// FetchMetrics polls /node_metrics.json?node_id=N (modern) or /metrics.json?node_id=N (legacy).
// Returns a flattened struct. Fields not present in either section are nil.
func (c *Client) FetchMetrics(ctx context.Context) (Metrics, error) {
	c.mu.Lock()
	cached := c.metricsEndpoint
	c.mu.Unlock()

	var candidates []string
	if cached != "" {
		candidates = append(candidates, cached)
		if cached == "/node_metrics.json" {
			candidates = append(candidates, "/metrics.json")
		} else {
			candidates = append(candidates, "/node_metrics.json")
		}
	} else {
		candidates = []string{"/node_metrics.json", "/metrics.json"}
	}

	var lastErr, decodeErr error
	for _, ep := range candidates {
		url := fmt.Sprintf("http://%s%s?node_id=%d", c.host, ep, c.nodeID)
		body, err := c.get(ctx, url)
		if err != nil {
			if ctx.Err() != nil {
				return Metrics{}, ctx.Err()
			}
			lastErr = err
			if errors.Is(err, ErrNotFound) || errors.Is(err, errInvalidResponseBody) {
				continue
			}
			return Metrics{}, err
		}

		m, err := parseMetrics(body)
		if err != nil {
			decodeErr = fmt.Errorf("%s: %w", ep, err)
			continue
		}

		c.mu.Lock()
		c.metricsEndpoint = ep
		c.mu.Unlock()

		return m, nil
	}
	if decodeErr != nil {
		return Metrics{}, decodeErr
	}
	return Metrics{}, lastErr
}
