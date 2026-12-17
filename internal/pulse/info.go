package pulse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// Node mirrors one entry of /nodes.json.
type Node struct {
	NodeID     *int   `json:"node_id"`
	EUI        string `json:"eui"`
	Available  *bool  `json:"available"`
	LastDataMS *int64 `json:"last_data_ms"`
}

// Status decodes only the router-link RSSI used by diagnostics.
type Status struct {
	WiFi struct {
		RSSI *int `json:"rssi"`
	} `json:"wifi_status"`
}

// A firmware placeholder in one optional field must not discard the other
// measurements. A missing or null field has no value, including for aliases.
func readDiagnostic[T any](firstErr *error, name string, fields ...json.RawMessage) *T {
	var fieldErr error
	for _, raw := range fields {
		if len(raw) == 0 {
			continue
		}
		var value *T
		if err := json.Unmarshal(raw, &value); err != nil {
			if fieldErr == nil {
				fieldErr = fmt.Errorf("%s: %w", name, err)
			}
		} else if value != nil {
			return value
		}
	}
	if *firstErr == nil {
		*firstErr = fieldErr
	}
	return nil
}

type wireNode struct {
	NodeID     *int            `json:"node_id"`
	EUI        json.RawMessage `json:"eui"`
	Available  json.RawMessage `json:"available"`
	LastDataMS json.RawMessage `json:"last_data_ms"`
}

func (wire wireNode) decode() (Node, error) {
	var err error
	n := Node{NodeID: wire.NodeID}
	if eui := readDiagnostic[string](&err, "eui", wire.EUI); eui != nil {
		n.EUI = *eui
	}
	n.Available = readDiagnostic[bool](&err, "available", wire.Available)
	n.LastDataMS = readDiagnostic[int64](&err, "last_data_ms", wire.LastDataMS)
	if n.Available == nil && n.LastDataMS == nil && n.EUI == "" && err != nil {
		return Node{}, fmt.Errorf("nodes decode: %w", err)
	}
	return n, nil
}

// FetchNode returns the bridge's view of the configured node (the pulse
// attached to the meter). Returns an error if the node is missing.
func (c *Client) FetchNode(ctx context.Context) (Node, error) {
	url := fmt.Sprintf("http://%s/nodes.json", c.host)
	body, err := c.get(ctx, url)
	if err != nil {
		return Node{}, err
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '{' {
		// Older firmware can return a single node without an ID.
		var n wireNode
		if err := json.Unmarshal(body, &n); err != nil {
			return Node{}, fmt.Errorf("nodes decode: %w", err)
		}
		if n.NodeID != nil && *n.NodeID != c.nodeID {
			return Node{}, fmt.Errorf("node %d not found in /nodes.json", c.nodeID)
		}
		return n.decode()
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil {
		return Node{}, fmt.Errorf("nodes decode: %w", err)
	}
	for _, entry := range entries {
		// Fields of unrelated nodes may be absent or have a different type.
		var n wireNode
		if err := json.Unmarshal(entry, &n); err != nil || n.NodeID == nil || *n.NodeID != c.nodeID {
			continue
		}
		return n.decode()
	}
	return Node{}, fmt.Errorf("node %d not found in /nodes.json", c.nodeID)
}

func (c *Client) FetchStatus(ctx context.Context) (Status, error) {
	url := fmt.Sprintf("http://%s/status.json?timeout=0", c.host)
	body, err := c.get(ctx, url)
	if err != nil {
		return Status{}, err
	}
	var s Status
	if err := json.Unmarshal(body, &s); err != nil {
		return Status{}, fmt.Errorf("status decode: %w", err)
	}
	return s, nil
}
