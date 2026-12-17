package pulse

import (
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

	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

// ErrNotFound indicates the requested bridge endpoint was not found (HTTP 404).
var ErrNotFound = errors.New("pulse: endpoint not found (HTTP 404)")

// ErrUnauthorized indicates that the bridge refused an authenticated request.
var ErrUnauthorized = errors.New("bridge access denied")

func bridgeAccessError(url string, status int) error {
	return fmt.Errorf("pulse %s: HTTP %d %s: %w", url, status, http.StatusText(status), ErrUnauthorized)
}

var errInvalidResponseBody = errors.New("invalid bridge response body")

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

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, bridgeAccessError(url, resp.StatusCode)
	case http.StatusNotFound:
		return nil, fmt.Errorf("pulse %s: %w", url, ErrNotFound)
	default:
		return nil, fmt.Errorf("pulse %s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBridgeResponse+1))
	if len(body) > maxBridgeResponse {
		return nil, fmt.Errorf("pulse %s: %w: exceeds %d bytes", url, errInvalidResponseBody, maxBridgeResponse)
	}
	if err != nil {
		return nil, fmt.Errorf("pulse %s: %w: %w", url, errInvalidResponseBody, err)
	}
	return body, nil
}

// TelegramCapture holds the original HTTP body and the telegrams decoded from it.
type TelegramCapture struct {
	Endpoint  string
	Payload   []byte
	Telegrams [][]sml.Reading
}

func (c *Client) FetchTelegrams(ctx context.Context) ([][]sml.Reading, error) {
	capture, err := c.FetchTelegramCapture(ctx)
	return capture.Telegrams, err
}

func (c *Client) orderedEndpoints(cached *string, primary, fallback string) [2]string {
	candidates := [2]string{primary, fallback}
	c.mu.Lock()
	if *cached == fallback {
		candidates[0], candidates[1] = fallback, primary
	}
	c.mu.Unlock()
	return candidates
}

func (c *Client) cacheEndpoint(cached *string, ep string) {
	c.mu.Lock()
	*cached = ep
	c.mu.Unlock()
}

func isFallbackRouteError(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, errInvalidResponseBody)
}

// FetchTelegramCapture selects an endpoint by its decoded readings. Unknown firmware
// routes may answer HTTP 200 with a UI page or an error document.
func (c *Client) FetchTelegramCapture(ctx context.Context) (TelegramCapture, error) {
	candidates := c.orderedEndpoints(&c.dataEndpoint, "/node_data.json", "/data.json")

	var routeErrors []error
	for _, ep := range candidates {
		url := fmt.Sprintf("http://%s%s?node_id=%d", c.host, ep, c.nodeID)
		body, err := c.get(ctx, url)
		if err != nil {
			if ctx.Err() != nil {
				return TelegramCapture{}, ctx.Err()
			}
			routeErrors = append(routeErrors, err)
			if !isFallbackRouteError(err) {
				return TelegramCapture{}, errors.Join(routeErrors...)
			}
			continue
		}

		frames, err := sml.ParseTelegrams(body)
		if len(frames) == 0 {
			if err == nil {
				err = errors.New("no meter readings")
			}
			routeErrors = append(routeErrors, fmt.Errorf("%s: %w (%d bytes)", ep, err, len(body)))
			continue
		}

		c.cacheEndpoint(&c.dataEndpoint, ep)
		return TelegramCapture{Endpoint: ep, Payload: body, Telegrams: frames}, nil
	}
	return TelegramCapture{}, errors.Join(routeErrors...)
}
