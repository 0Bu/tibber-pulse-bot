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
		var n Node
		if err := json.Unmarshal(body, &n); err != nil {
			return Node{}, fmt.Errorf("nodes decode: %w", err)
		}
		if n.NodeID == nil || *n.NodeID == c.nodeID {
			return n, nil
		}
	} else {
		var entries []json.RawMessage
		if err := json.Unmarshal(body, &entries); err != nil {
			return Node{}, fmt.Errorf("nodes decode: %w", err)
		}
		for _, entry := range entries {
			// Fields of unrelated nodes may be absent or have a different type.
			var identity struct {
				NodeID *int `json:"node_id"`
			}
			if err := json.Unmarshal(entry, &identity); err != nil || identity.NodeID == nil || *identity.NodeID != c.nodeID {
				continue
			}
			var n Node
			if err := json.Unmarshal(entry, &n); err != nil {
				return Node{}, fmt.Errorf("node %d decode: %w", c.nodeID, err)
			}
			return n, nil
		}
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
