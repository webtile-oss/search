// Package client provides an engine.Service client that talks to a running
// webtile-search daemon over a Unix domain socket or HTTP base URL.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	unixRequestHost = "webtile-search.local"
	dialTimeout     = 5 * time.Second
	maxIdleConns    = 4
	maxResponseSize = 64 << 20 // 64 MiB

	pathLiveness    = "/health/liveness"
	pathReadiness   = "/health/readiness"
	pathSearch      = "/v1/search"
	pathSearchBatch = "/v1/search/batch"
	pathLookup      = "/v1/lookup"
	pathEngines     = "/v1/engines"

	pathDaemonShutdown = "/v1/daemon/shutdown"
)

// Client implements engine.Service against a local or loopback webtile-search HTTP/Unix daemon.
type Client struct {
	http      *http.Client
	baseURL   string
	authToken string
}

var _ engine.Service = (*Client)(nil)

// NewUnix constructs a Client communicating over the Unix domain socket at socketPath.
func NewUnix(socketPath, authToken string) (*Client, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, serr.New(serr.CodeInvalidRequest, "unix socket path is required")
	}
	tr := newLocalTransport(func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := VerifyUnixSocket(socketPath); err != nil {
			return nil, err
		}
		d := net.Dialer{Timeout: dialTimeout}
		return d.DialContext(ctx, "unix", socketPath)
	})
	return &Client{
		http:      &http.Client{Transport: tr},
		baseURL:   "http://" + unixRequestHost,
		authToken: authToken,
	}, nil
}

// NewHTTP constructs a Client communicating with the HTTP daemon at baseURL.
func NewHTTP(baseURL, authToken string) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("invalid daemon base URL %q", baseURL))
	}
	tr := newLocalTransport(func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: dialTimeout}
		return d.DialContext(ctx, network, addr)
	})
	return &Client{
		http:      &http.Client{Transport: tr},
		baseURL:   strings.TrimSuffix(u.String(), "/"),
		authToken: authToken,
	}, nil
}

func newLocalTransport(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext:  dial,
		MaxIdleConns: maxIdleConns,
		Protocols:    &protocols,
	}
}

// CloseIdleConnections closes any idle pooled connections held by the client.
func (c *Client) CloseIdleConnections() {
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// Search executes a single search via POST /v1/search.
func (c *Client) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	var out engine.SearchResult
	if err := c.post(ctx, pathSearch, q, &out); err != nil {
		return engine.SearchResult{}, err
	}
	return out, nil
}

// SearchBatch executes a batch search via POST /v1/search/batch.
func (c *Client) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	var out engine.BatchResult
	if err := c.post(ctx, pathSearchBatch, req, &out); err != nil {
		return engine.BatchResult{}, err
	}
	return out, nil
}

// Lookup executes a direct entity lookup via POST /v1/lookup.
func (c *Client) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	var out engine.LookupResult
	if err := c.post(ctx, pathLookup, req, &out); err != nil {
		return engine.LookupResult{}, err
	}
	return out, nil
}

// Engines lists registered engines via GET /v1/engines.
func (c *Client) Engines(ctx context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	p := pathEngines
	if vertical != "" {
		p += "?vertical=" + url.QueryEscape(string(vertical))
	}
	var out engine.EnginesResult
	if err := c.do(ctx, http.MethodGet, p, nil, &out); err != nil {
		return engine.EnginesResult{}, err
	}
	return out, nil
}

// Readiness implements engine.Service by querying GET /health/readiness.
// Transport or decode errors yield ReadinessInfo{Ready: false}.
func (c *Client) Readiness(ctx context.Context) engine.ReadinessInfo {
	info, err := c.ProbeReadiness(ctx)
	if err != nil {
		return engine.ReadinessInfo{Ready: false}
	}
	return info
}

// ProbeReadiness queries GET /health/readiness and returns both the decoded ReadinessInfo
// (for HTTP 200 and 503) and any transport or wire error.
func (c *Client) ProbeReadiness(ctx context.Context) (engine.ReadinessInfo, error) {
	status, data, err := c.rawDo(ctx, http.MethodGet, pathReadiness, nil)
	if err != nil {
		return engine.ReadinessInfo{}, err
	}
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		return engine.ReadinessInfo{}, decodeWireError(status, data)
	}
	var info engine.ReadinessInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return engine.ReadinessInfo{}, serr.Wrap(serr.CodeDaemonUnavailable, "invalid readiness JSON from daemon", err)
	}
	return info, nil
}

// Shutdown asks the daemon to exit gracefully through POST /v1/daemon/shutdown. Daemons from 0.1.0
// and older do not have the route and answer NOT_FOUND.
func (c *Client) Shutdown(ctx context.Context) error {
	status, data, err := c.rawDo(ctx, http.MethodPost, pathDaemonShutdown, []byte("{}"))
	if err != nil {
		return err
	}
	// Only 202 means the route exists; anything else is the answer of a daemon without it.
	if status != http.StatusAccepted {
		return decodeWireError(status, data)
	}
	return nil
}

// Liveness probes GET /health/liveness.
func (c *Client) Liveness(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, pathLiveness, nil, nil)
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return serr.Wrap(serr.CodeInvalidRequest, "encode request payload", err)
	}
	return c.do(ctx, http.MethodPost, path, body, out)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	status, data, err := c.rawDo(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return decodeWireError(status, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return serr.Wrap(serr.CodeInternal, "daemon returned invalid JSON", err)
	}
	return nil
}

func (c *Client) rawDo(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return 0, nil, serr.Wrap(serr.CodeInvalidRequest, "build request", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, nil, fmt.Errorf("client %s: %w", path, ctxErr)
		}
		var se *serr.Error
		if errors.As(err, &se) {
			return 0, nil, se
		}
		return 0, nil, serr.Wrap(serr.CodeDaemonUnavailable, "daemon unreachable", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, nil, fmt.Errorf("client %s: %w", path, ctxErr)
		}
		return 0, nil, serr.Wrap(serr.CodeDaemonUnavailable, "read daemon response", err)
	}
	if int64(len(data)) > maxResponseSize {
		return 0, nil, serr.New(serr.CodeBodyTooLarge, "daemon response exceeded 64 MiB limit")
	}
	return resp.StatusCode, data, nil
}

func decodeWireError(status int, data []byte) error {
	var env struct {
		Error struct {
			Code    serr.Code `json:"code"`
			Message string    `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err == nil && env.Error.Code != "" {
		msg := env.Error.Message
		if msg == "" {
			msg = http.StatusText(status)
		}
		return serr.New(env.Error.Code, msg)
	}
	return serr.New(codeForHTTPStatus(status), fmt.Sprintf("daemon returned HTTP %d", status))
}

func codeForHTTPStatus(status int) serr.Code {
	switch status {
	case http.StatusBadRequest:
		return serr.CodeInvalidRequest
	case http.StatusUnauthorized:
		return serr.CodeUnauthorized
	case http.StatusForbidden:
		return serr.CodeForbiddenHost
	case http.StatusNotFound:
		return serr.CodeNotFound
	case http.StatusMethodNotAllowed:
		return serr.CodeMethodNotAllowed
	case http.StatusRequestEntityTooLarge:
		return serr.CodeBodyTooLarge
	case http.StatusUnsupportedMediaType:
		return serr.CodeUnsupportedMediaType
	case http.StatusTooManyRequests:
		return serr.CodeQueueTimeout
	case http.StatusServiceUnavailable:
		return serr.CodeDaemonUnavailable
	case http.StatusGatewayTimeout:
		return serr.CodeUpstreamTimeout
	case http.StatusBadGateway:
		return serr.CodeFetchFailed
	default:
		return serr.CodeInternal
	}
}

// IsUnreachable reports whether err indicates the daemon could not be reached.
func IsUnreachable(err error) bool {
	code, ok := serr.CodeOf(err)
	return ok && code == serr.CodeDaemonUnavailable && !errors.Is(err, context.Canceled)
}
