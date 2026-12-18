// Package httpapi serves the Webtile Search HTTP REST API, health probes,
// metrics endpoint, and Streamable HTTP MCP transport.
package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	pathSearch      = "/v1/search"
	pathSearchBatch = "/v1/search/batch"
	pathLookup      = "/v1/lookup"
	pathEngines     = "/v1/engines"
	pathLiveness    = "/health/liveness"
	pathReadiness   = "/health/readiness"
	pathMetrics     = "/metrics"
	pathMCP         = "/mcp"

	pathDaemonShutdown = "/v1/daemon/shutdown"

	maxBodyBytes    int64 = 1 << 20 // 1 MiB
	bodyReadTimeout       = 30 * time.Second
	requestGrace          = 10 * time.Second
	enginesTimeout        = 15 * time.Second
)

var defaultAllowedHosts = []string{
	"localhost",
	"127.0.0.1",
	"::1",
	"webtile-search.local",
}

// ErrorBody is the nested error object in HTTP error responses.
type ErrorBody struct {
	Code    serr.Code `json:"code"`
	Message string    `json:"message"`
}

// ErrorEnvelope is the canonical wire error payload: {"error":{"code":"...","message":"..."}}.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

type route struct {
	method string
	serve  http.HandlerFunc
}

type handler struct {
	svc        engine.Service
	metrics    http.Handler
	mcp        http.Handler
	onActivity func()
	shutdown   func()
	logger     *slog.Logger
	routes     map[string]route
}

// Option customizes NewHandler.
type Option func(*handler)

// WithShutdown serves POST /v1/daemon/shutdown, which calls fn after answering so the daemon exits
// gracefully. A newer binary uses it to replace an outdated daemon. The route requires a JSON body, so
// a browser cannot reach it with a cross-site form post, and it sits behind the same Host allowlist and
// Bearer check as every other route.
func WithShutdown(fn func()) Option {
	return func(h *handler) { h.shutdown = fn }
}

// NewHandler builds the HTTP handler for Webtile Search with Host allowlist enforcement,
// optional Bearer authentication, body size limits, strict JSON decoding, and security headers.
func NewHandler(
	svc engine.Service,
	cfg config.Config,
	metricsHandler http.Handler,
	mcpHandler http.Handler,
	onActivity func(),
	opts ...Option,
) http.Handler {
	h := &handler{
		svc:        svc,
		metrics:    metricsHandler,
		mcp:        mcpHandler,
		onActivity: onActivity,
		logger:     slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	h.routes = map[string]route{
		pathSearch:      {method: http.MethodPost, serve: h.handleSearch},
		pathSearchBatch: {method: http.MethodPost, serve: h.handleSearchBatch},
		pathLookup:      {method: http.MethodPost, serve: h.handleLookup},
		pathEngines:     {method: http.MethodGet, serve: h.handleEngines},
		pathLiveness:    {method: http.MethodGet, serve: h.handleLiveness},
		pathReadiness:   {method: http.MethodGet, serve: h.handleReadiness},
		pathMetrics:     {method: http.MethodGet, serve: h.handleMetrics},
	}
	if h.shutdown != nil {
		h.routes[pathDaemonShutdown] = route{method: http.MethodPost, serve: h.handleShutdown}
	}

	var next http.Handler = h
	next = h.trackActivity(next)
	if cfg.AuthToken != "" {
		next = h.requireBearer(cfg.AuthToken, next)
	}
	next = h.checkHost(buildAllowedHosts(cfg.AllowedHosts), next)
	next = h.securityHeaders(next)
	return h.recoverPanics(next)
}

func (h *handler) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer h.answerPanic(w, r)
		next.ServeHTTP(w, r)
	})
}

func (h *handler) answerPanic(w http.ResponseWriter, r *http.Request) {
	if v := recover(); v != nil {
		h.logger.ErrorContext(r.Context(), "panic serving http request",
			"path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
		h.writeError(w, r, serr.CodeInternal, "internal error")
	}
}

func (h *handler) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// checkHost refuses a request whose Host or, when it carries one, Origin is not an allowed host of this listener. A browser
// page on another site sends its own Origin, so refusing a foreign Origin stops it from using the local daemon. Requests
// without an Origin, such as CLI clients and agents, are not affected.
func (h *handler) checkHost(allowed map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, ok := extractHostName(r.Host)
		if !ok || !allowed[host] {
			h.refuseUnread(w, r, serr.CodeForbiddenHost, "host is not allowed on this listener")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, allowed) {
			h.refuseUnread(w, r, serr.CodeForbiddenHost, "origin is not allowed on this listener")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether origin is an http or https origin of an allowed host: no userinfo, path, query or fragment.
func originAllowed(origin string, allowed map[string]bool) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	name, ok := extractHostName(u.Host)
	return ok && allowed[name]
}

func (h *handler) requireBearer(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLiveness(r) || bearerMatches(r.Header.Get("Authorization"), token) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refuseUnread(w, r, serr.CodeUnauthorized, "missing or invalid bearer token")
	})
}

func (h *handler) trackActivity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.onActivity != nil && !isLiveness(r) {
			h.onActivity()
		}
		next.ServeHTTP(w, r)
	})
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == pathMCP {
		h.handleMCP(w, r)
		return
	}
	rt, ok := h.routes[r.URL.Path]
	switch {
	case !ok:
		h.refuseUnread(w, r, serr.CodeNotFound, "no such route")
	case r.Method != rt.method:
		w.Header().Set("Allow", rt.method)
		h.refuseUnread(w, r, serr.CodeMethodNotAllowed, "method not allowed")
	case rt.method == http.MethodGet:
		closeUnreadBody(w, r)
		rt.serve(w, r)
	default:
		rt.serve(w, r)
	}
}

func (h *handler) handleLiveness(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, r, http.StatusOK, struct {
		Status string `json:"status"`
	}{Status: "ok"})
}

func (h *handler) handleReadiness(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.writeJSON(w, r, http.StatusServiceUnavailable, engine.ReadinessInfo{Ready: false})
		return
	}
	info := h.svc.Readiness(r.Context())
	status := http.StatusOK
	if !info.Ready {
		status = http.StatusServiceUnavailable
	}
	h.writeJSON(w, r, status, info)
}

func (h *handler) handleShutdown(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !h.readJSON(w, r, &req) {
		return
	}
	h.logger.InfoContext(r.Context(), "daemon shutdown requested")
	h.writeJSON(w, r, http.StatusAccepted, struct {
		Status string `json:"status"`
	}{Status: "stopping"})
	h.shutdown()
}

func (h *handler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if h.metrics == nil {
		h.writeError(w, r, serr.CodeNotFound, "metrics handler is not configured")
		return
	}
	h.metrics.ServeHTTP(w, r)
}

func (h *handler) handleMCP(w http.ResponseWriter, r *http.Request) {
	if h.mcp == nil {
		h.refuseUnread(w, r, serr.CodeNotFound, "mcp handler is not configured")
		return
	}
	if r.Method != http.MethodPost {
		closeUnreadBody(w, r)
		h.mcp.ServeHTTP(w, r)
		return
	}
	var data []byte
	if !h.readBody(w, r, func(body io.Reader) error {
		var err error
		data, err = io.ReadAll(body)
		if err != nil {
			return decodeError(err)
		}
		return nil
	}) {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	h.mcp.ServeHTTP(w, r)
}

func (h *handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	var q engine.Query
	if !h.readJSON(w, r, &q) {
		return
	}
	if err := q.ApplyDefaults(); err != nil {
		h.fail(w, r, err)
		return
	}
	if h.svc == nil {
		h.fail(w, r, serr.New(serr.CodeInternal, "service is nil"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(q.TimeoutMs)*time.Millisecond+requestGrace)
	defer cancel()

	res, err := h.svc.Search(ctx, q)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

func (h *handler) handleSearchBatch(w http.ResponseWriter, r *http.Request) {
	var req engine.BatchRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	// M4: spillToFiles defaults to false on REST API.
	if err := req.ApplyDefaults(false); err != nil {
		h.fail(w, r, err)
		return
	}
	if h.svc == nil {
		h.fail(w, r, serr.New(serr.CodeInternal, "service is nil"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(req.TimeoutMs)*time.Millisecond+requestGrace)
	defer cancel()

	res, err := h.svc.SearchBatch(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

func (h *handler) handleLookup(w http.ResponseWriter, r *http.Request) {
	var req engine.LookupRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	if err := req.ApplyDefaults(); err != nil {
		h.fail(w, r, err)
		return
	}
	if h.svc == nil {
		h.fail(w, r, serr.New(serr.CodeInternal, "service is nil"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(req.TimeoutMs)*time.Millisecond+requestGrace)
	defer cancel()

	res, err := h.svc.Lookup(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

func (h *handler) handleEngines(w http.ResponseWriter, r *http.Request) {
	vertical := engine.Vertical(strings.TrimSpace(r.URL.Query().Get("vertical")))
	if vertical != "" && !engine.ValidVertical(vertical) {
		h.fail(w, r, serr.New(serr.CodeInvalidRequest, "invalid vertical: "+string(vertical)))
		return
	}
	if h.svc == nil {
		h.fail(w, r, serr.New(serr.CodeInternal, "service is nil"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), enginesTimeout)
	defer cancel()

	res, err := h.svc.Engines(ctx, vertical)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

func (h *handler) readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !isJSONMediaType(r.Header.Get("Content-Type")) {
		h.refuseUnread(w, r, serr.CodeUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	return h.readBody(w, r, func(body io.Reader) error {
		return decodeStrictJSON(body, dst)
	})
}

func (h *handler) readBody(w http.ResponseWriter, r *http.Request, fn func(io.Reader) error) bool {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("set body read deadline: %w", err))
		return false
	}
	if err := fn(http.MaxBytesReader(w, r.Body, maxBodyBytes)); err != nil {
		w.Header().Set("Connection", "close")
		var se *serr.Error
		if errors.Is(err, os.ErrDeadlineExceeded) && errors.As(err, &se) {
			h.writeError(w, r, se.Code, se.Message)
			return false
		}
		h.fail(w, r, err)
		return false
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("clear body read deadline: %w", err))
		return false
	}
	return true
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "http request cancelled", "path", r.URL.Path, "error", err)
		return
	}
	var se *serr.Error
	if !errors.As(err, &se) {
		h.logger.ErrorContext(r.Context(), "http request failed", "path", r.URL.Path, "error", err)
		h.writeError(w, r, serr.CodeInternal, "internal error")
		return
	}
	if se.Code == serr.CodeInternal {
		h.logger.ErrorContext(r.Context(), "http request failed", "path", r.URL.Path, "error", err)
	}
	h.writeError(w, r, se.Code, se.Message)
}

func (h *handler) refuseUnread(w http.ResponseWriter, r *http.Request, code serr.Code, msg string) {
	closeUnreadBody(w, r)
	h.writeError(w, r, code, msg)
}

func (h *handler) writeError(w http.ResponseWriter, r *http.Request, code serr.Code, msg string) {
	h.writeJSON(w, r, serr.HTTPStatus(code), ErrorEnvelope{
		Error: ErrorBody{
			Code:    code,
			Message: msg,
		},
	})
}

func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		h.logger.DebugContext(r.Context(), "write json response failed", "path", r.URL.Path, "error", err)
	}
}

func closeUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

func isLiveness(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == pathLiveness
}

func buildAllowedHosts(extra []string) map[string]bool {
	allowed := make(map[string]bool, len(defaultAllowedHosts)+len(extra))
	for _, host := range defaultAllowedHosts {
		allowed[host] = true
	}
	for _, host := range extra {
		if name, ok := extractHostName(strings.TrimSpace(host)); ok {
			allowed[name] = true
		}
	}
	return allowed
}

func extractHostName(hostport string) (string, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", false
	}
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(host), true
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		inner := hostport[1 : len(hostport)-1]
		if addr, err := netip.ParseAddr(inner); err == nil {
			return addr.String(), true
		}
		return "", false
	}
	if addr, err := netip.ParseAddr(hostport); err == nil {
		return addr.String(), true
	}
	if strings.Contains(hostport, ":") {
		return "", false
	}
	return strings.ToLower(hostport), true
}

func bearerMatches(authorization, expected string) bool {
	if expected == "" {
		return false
	}
	scheme, rest, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	presented := strings.TrimLeft(rest, " ")
	pSum := sha256.Sum256([]byte(presented))
	eSum := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(pSum[:], eSum[:]) == 1
}

func isJSONMediaType(contentType string) bool {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return false
	}
	charset, hasCharset := params["charset"]
	return !hasCharset || strings.EqualFold(charset, "utf-8")
}

func decodeStrictJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	var trailing json.RawMessage
	switch err := dec.Decode(&trailing); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return serr.New(serr.CodeInvalidRequest, "request body must contain a single JSON object")
	default:
		return decodeError(err)
	}
}

func decodeError(err error) error {
	var tooLarge *http.MaxBytesError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &tooLarge):
		return serr.New(serr.CodeBodyTooLarge, "request body must not exceed 1 MiB")
	case errors.Is(err, os.ErrDeadlineExceeded):
		return serr.Wrap(serr.CodeInvalidRequest, "request body timed out", err)
	case errors.Is(err, io.EOF):
		return serr.New(serr.CodeInvalidRequest, "request body must contain a JSON object")
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("field %s has the wrong JSON type", typeErr.Field))
	case errors.As(err, &typeErr):
		return serr.New(serr.CodeInvalidRequest, "request body has the wrong JSON type")
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return serr.New(serr.CodeInvalidRequest, err.Error())
	default:
		return serr.New(serr.CodeInvalidRequest, "request body is not valid JSON")
	}
}
