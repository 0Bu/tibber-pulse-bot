package pulse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNotFound indicates the requested bridge endpoint was not found (HTTP 404).
var ErrNotFound = errors.New("pulse: endpoint not found (HTTP 404)")

type Client struct {
	host     string
	hostErr  error
	password string
	nodeID   int
	http     *http.Client

	mu              sync.Mutex
	dataEndpoint    string
	metricsEndpoint string
}

func parseHost(address string) (string, error) {
	address = strings.TrimSpace(address)
	if ip, err := netip.ParseAddr(address); err == nil && ip.Is6() && ip.Zone() == "" {
		return "[" + ip.String() + "]", nil
	}
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("invalid bridge address: use a host or IP and optional port")
	}
	if u.Scheme != "http" && u.Scheme != "ws" {
		return "", errors.New("unsupported bridge transport: only http:// and ws:// are supported")
	}
	if u.EscapedPath() != "" && u.EscapedPath() != "/" && !(u.Scheme == "ws" && u.EscapedPath() == "/ws") {
		return "", errors.New("invalid bridge address path")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", errors.New("invalid bridge port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("invalid bridge port")
	}
	// Preserve escaped zone identifiers in bracketed IPv6 addresses.
	return strings.TrimPrefix((&url.URL{Host: u.Host}).String(), "//"), nil
}

func ValidateHost(host string) error {
	_, err := parseHost(host)
	return err
}

func NewClient(host, password string, nodeID int) *Client {
	parsed, err := parseHost(host)
	return &Client{
		host:     parsed,
		hostErr:  err,
		password: password,
		nodeID:   nodeID,
		http:     &http.Client{Timeout: 15 * time.Second},
	}
}

// Host returns the sanitized bridge host or IP.
func (c *Client) Host() string {
	return c.host
}

// Limit the decompressed body, including replies with no Content-Length. A
// bridge normally returns a few hundred bytes per telegram.
const maxBridgeResponse = 1 << 20

// get issues an authenticated GET against the bridge and returns the raw
// response body. Shared by every endpoint (data/metrics/nodes/status);
// the payload may be binary SML or JSON depending on the URL.
func (c *Client) get(ctx context.Context, url string) ([]byte, error) {
	if c.hostErr != nil {
		return nil, c.hostErr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("admin", c.password)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, ErrUnauthorized
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("pulse %s: %w", url, ErrNotFound)
		}
		return nil, fmt.Errorf("pulse %s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBridgeResponse+1))
	if len(body) > maxBridgeResponse {
		return nil, fmt.Errorf("pulse response exceeds %d bytes", maxBridgeResponse)
	}
	return body, err
}

// FetchData returns the raw response body of /node_data.json?node_id=<n> (modern)
// or /data.json?node_id=<n> (legacy).
// For SML meters this is a binary SML 1.04 stream containing one or more frames.
func (c *Client) FetchData(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	cached := c.dataEndpoint
	c.mu.Unlock()

	var candidates []string
	if cached != "" {
		candidates = append(candidates, cached)
		if cached == "/node_data.json" {
			candidates = append(candidates, "/data.json")
		} else {
			candidates = append(candidates, "/node_data.json")
		}
	} else {
		candidates = []string{"/node_data.json", "/data.json"}
	}

	var lastErr, invalidData error
	for _, ep := range candidates {
		url := fmt.Sprintf("http://%s%s?node_id=%d", c.host, ep, c.nodeID)
		body, err := c.get(ctx, url)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}

		// Some firmware serves the SPA shell with HTTP 200 on unknown paths.
		if len(bytes.TrimSpace(body)) == 0 || strings.HasPrefix(http.DetectContentType(body), "text/html") {
			invalidData = fmt.Errorf("pulse %s returned empty data or HTML", ep)
			continue
		}

		c.mu.Lock()
		c.dataEndpoint = ep
		c.mu.Unlock()

		return body, nil
	}
	if invalidData != nil {
		return nil, invalidData
	}
	return nil, lastErr
}
