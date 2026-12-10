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
	NodeID       *int            `json:"node_id"`
	Voltage      json.RawMessage `json:"battery_voltage"`
	Temp         json.RawMessage `json:"temperature"`
	RSSI         json.RawMessage `json:"avg_rssi"`
	NodeVoltage  json.RawMessage `json:"node_battery_voltage"`
	NodeTemp     json.RawMessage `json:"node_temperature"`
	NodeRSSI     json.RawMessage `json:"node_avg_rssi"`
	CorruptCount json.RawMessage `json:"meter_corrupt_reading_count_recv"`
}

type metricsEnvelope struct {
	wireMetrics
	NodeStatus     *wireMetrics    `json:"node_status"`
	Node           *wireMetrics    `json:"node"`
	IR             json.RawMessage `json:"ir"`
	Hub            json.RawMessage `json:"hub"`
	HubAttachments json.RawMessage `json:"hub_attachments"`
}

type counterSection struct {
	Invalid  json.RawMessage `json:"invalid_meter_readings_count"`
	Received json.RawMessage `json:"meter_corrupt_reading_count_recv"`
}

func (env metricsEnvelope) corruptReadings(firstErr *error, nodeCount json.RawMessage) *int {
	var counterErr error
	var empty counterSection
	ir := cmp.Or(readDiagnostic[counterSection](&counterErr, "ir", env.IR), &empty)
	hub := cmp.Or(readDiagnostic[counterSection](&counterErr, "hub", env.Hub), &empty)
	attachments := cmp.Or(readDiagnostic[counterSection](&counterErr, "hub_attachments", env.HubAttachments), &empty)

	// A cumulative counter from any supported source is sufficient. A hub's
	// interval delta cannot supply this value to Home Assistant.
	count := readDiagnostic[int](&counterErr, "corrupt_readings", ir.Invalid, hub.Received, attachments.Received, nodeCount)
	if count == nil && *firstErr == nil {
		*firstErr = counterErr
	}
	return count
}

func parseMetrics(body []byte, nodeID int) (Metrics, error) {
	var env metricsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Metrics{}, fmt.Errorf("metrics decode: %w", err)
	}
	// Accept older replies without node_id; a conflicting ID would assign
	// this node's measurements to the meter selected by the operator.
	for _, section := range []*wireMetrics{&env.wireMetrics, env.Node, env.NodeStatus} {
		if section != nil && section.NodeID != nil && *section.NodeID != nodeID {
			return Metrics{}, fmt.Errorf("metrics for node %d, requested node %d", *section.NodeID, nodeID)
		}
	}
	node := cmp.Or(env.Node, env.NodeStatus, &env.wireMetrics)
	var fieldErr error
	m := Metrics{
		BatteryVoltage:        readDiagnostic[float64](&fieldErr, "battery_voltage", node.Voltage, node.NodeVoltage),
		Temperature:           readDiagnostic[float64](&fieldErr, "temperature", node.Temp, node.NodeTemp),
		AvgRSSI:               readDiagnostic[float64](&fieldErr, "avg_rssi", node.RSSI, node.NodeRSSI),
		MeterCorruptCountRecv: env.corruptReadings(&fieldErr, node.CorruptCount),
	}
	if fieldErr != nil {
		return m, fieldErr
	}
	if m == (Metrics{}) {
		return Metrics{}, errors.New("metrics response contains no supported measurements")
	}
	return m, nil
}

// FetchMetrics polls /node_metrics.json?node_id=N (modern) or /metrics.json?node_id=N (legacy).
// If neither route provides a clean response, its error accompanies any valid
// measurements recovered from the preferred route.
func (c *Client) FetchMetrics(ctx context.Context) (Metrics, error) {
	candidates := [2]string{"/node_metrics.json", "/metrics.json"}
	c.mu.Lock()
	if c.metricsEndpoint == candidates[1] {
		candidates[0], candidates[1] = candidates[1], candidates[0]
	}
	c.mu.Unlock()

	var routeErrors []error
	var partial Metrics
	for _, ep := range candidates {
		url := fmt.Sprintf("http://%s%s?node_id=%d", c.host, ep, c.nodeID)
		body, err := c.get(ctx, url)
		if err != nil {
			if ctx.Err() != nil {
				return Metrics{}, ctx.Err()
			}
			routeErrors = append(routeErrors, err)
			if errors.Is(err, ErrNotFound) || errors.Is(err, errInvalidResponseBody) {
				continue
			}
			return partial, errors.Join(routeErrors...)
		}

		m, err := parseMetrics(body, c.nodeID)
		if err != nil {
			if partial == (Metrics{}) {
				partial = m
			}
			routeErrors = append(routeErrors, fmt.Errorf("%s: %w", ep, err))
			continue
		}

		c.mu.Lock()
		c.metricsEndpoint = ep
		c.mu.Unlock()

		return m, nil
	}
	return partial, errors.Join(routeErrors...)
}
