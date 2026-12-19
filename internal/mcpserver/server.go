// Package mcpserver exposes Webtile Search capabilities as a native Model Context Protocol server
// registering four strict closed-schema tools: search, search_batch, lookup, and engines.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

// Tool names forming the MCP wire contract.
const (
	ToolSearch      = "search"
	ToolSearchBatch = "search_batch"
	ToolLookup      = "lookup"
	ToolEngines     = "engines"

	toolDeadlineGrace       = 10 * time.Second
	defaultEnginesTime      = 15 * time.Second
	maxEchoNameBytes        = 64
	internalMessage         = "internal error"
	mcpDefaultMaxResults    = 5
	mcpDefaultSnippetChars  = 200
	mcpDefaultBatchMaxChars = 16000
	detailCompact           = "compact"
	detailFull              = "full"
)

var fieldNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

type errorPayload struct {
	Code    serr.Code `json:"code"`
	Message string    `json:"message"`
}

type enginesArgs struct {
	Vertical engine.Vertical `json:"vertical,omitempty"`
}

// NoticeRepeat is how long a session waits after attaching the notice before it attaches it again. The notice text itself
// never says how often it comes back. It is a variable so that a test can shorten it.
var NoticeRepeat = time.Hour

// sessionNotice hands out the notice of a server: with the first successful tool result, and again with a later one
// whenever every has passed since it was last given, so an update offer that the user put off comes back.
type sessionNotice struct {
	provider engine.UpdateNoticeProvider
	every    time.Duration
	now      func() time.Time

	mu    sync.Mutex
	given bool
	last  time.Time
}

func (n *sessionNotice) take() string {
	if n == nil || n.provider == nil {
		return ""
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.now()
	if n.given && (n.every <= 0 || now.Sub(n.last) < n.every) {
		return ""
	}
	text := strings.TrimSpace(n.provider.PendingNotice())
	if text == "" {
		return ""
	}
	n.given, n.last = true, now
	return text
}

// updateInstructions is implemented by a notice provider that knows of a newer release when the session starts.
type updateInstructions interface {
	UpdateInstructions() string
}

// New constructs an MCP server named "webtile-search" with the 4 strict closed-schema tools.
func New(svc engine.Service, notice engine.UpdateNoticeProvider) *mcp.Server {
	return NewWithLogger(svc, notice, nil)
}

// DefaultInstructions are sent to MCP clients during initialization so harnesses that show server summaries on the
// first turn describe Webtile Search accurately. The first 220 characters name the tools and say when to use them,
// because Codex cuts the deferred tool summary at about 250 characters.
const DefaultInstructions = "Use search or search_batch to find web pages, docs, packages, papers, code, news and discussions; " +
	"use lookup for an exact package, GitHub repo, DOI/arXiv ID, Wikipedia page or llms.txt; engines shows health." +
	" Every result carries a verdict: ok, partial or unavailable. Read a known URL with webtile-scrape."

// serverInstructions returns DefaultInstructions, followed by the update instruction when notice knows of a newer release
// at start.
func serverInstructions(notice engine.UpdateNoticeProvider) string {
	if ui, ok := notice.(updateInstructions); ok {
		if extra := strings.TrimSpace(ui.UpdateInstructions()); extra != "" {
			return DefaultInstructions + "\n" + extra
		}
	}
	return DefaultInstructions
}

// NewWithLogger constructs an MCP server using the provided logger (or slog.Default when nil).
func NewWithLogger(svc engine.Service, notice engine.UpdateNoticeProvider, logger *slog.Logger) *mcp.Server {
	if logger == nil {
		logger = slog.Default()
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:        brand.MCPServerName(),
		Title:       brand.MCPServerTitle(),
		Description: brand.Tagline,
		Version:     version.Version,
		WebsiteURL:  brand.SiteURL,
	}, &mcp.ServerOptions{Instructions: serverInstructions(notice)})

	sn := &sessionNotice{provider: notice, every: NoticeRepeat, now: time.Now}
	srv.AddTool(searchTool(), wrapTool(ToolSearch, logger, sn, searchHandler(svc)))
	srv.AddTool(searchBatchTool(), wrapTool(ToolSearchBatch, logger, sn, searchBatchHandler(svc)))
	srv.AddTool(lookupTool(), wrapTool(ToolLookup, logger, sn, lookupHandler(svc)))
	srv.AddTool(enginesTool(), wrapTool(ToolEngines, logger, sn, enginesHandler(svc)))
	return srv
}

// RunStdio serves srv over newline-delimited JSON-RPC read from in and written to out. It returns when the client closes
// in or the session fails. out receives only JSON-RPC frames. Closing in and out is left to the caller.
//
// A line that is not JSON gets a -32700 Parse error, and a JSON value that the SDK would reject gets a -32600 Invalid
// Request; each is answered on out and the session goes on (see frameReader).
//
// When in ends, RunStdio waits up to stdinDrainTimeout for the requests that it read to be answered and written, so a
// client that pipes its requests and closes stdin at once still receives every response, and a tool call that is still
// running is not cancelled by the end of input. A request that the client cancels is not waited for: the SDK still
// answers it, with an isError result, and the tool logs the cancellation at debug level.
func RunStdio(ctx context.Context, srv *mcp.Server, in io.Reader, out io.Writer) error {
	pending := newPendingRequests()
	frames := &responseWriter{out: out, pending: pending}
	transport := &mcp.IOTransport{
		Reader: io.NopCloser(&frameReader{ctx: ctx, in: in, pending: pending, frames: frames}),
		Writer: nopWriteCloser{Writer: frames},
	}
	if err := srv.Run(ctx, transport); err != nil {
		return fmt.Errorf("serve mcp over stdio: %w", err)
	}
	return nil
}

// nopWriteCloser adds a no-op Close to an io.Writer, so the caller keeps ownership of the stream.
type nopWriteCloser struct {
	io.Writer
}

// Close does nothing.
func (nopWriteCloser) Close() error {
	return nil
}

// NewStreamableHTTPHandler returns a stateless Streamable HTTP handler for srv.
// Host allowlist and Bearer authentication must be enforced by the outer HTTP middleware.
func NewStreamableHTTPHandler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{
			Stateless:                  true,
			DisableLocalhostProtection: true,
		},
	)
}

func searchTool() *mcp.Tool {
	title := brand.ToolTitle("")
	return &mcp.Tool{
		Name:        ToolSearch,
		Title:       title,
		Description: "Search across primary-source vertical APIs and web metasearch engines with RRF fusion and 3-state honesty.",
		InputSchema: json.RawMessage(searchInputSchema),
		Annotations: toolAnnotations(title, true),
	}
}

func searchBatchTool() *mcp.Tool {
	title := brand.ToolTitle("Batch")
	return &mcp.Tool{
		Name:        ToolSearchBatch,
		Title:       title,
		Description: "Execute 1 to 10 search queries concurrently with automatic spill-to-files above 16,000 characters.",
		InputSchema: json.RawMessage(searchBatchInputSchema),
		Annotations: toolAnnotations(title, true),
	}
}

func lookupTool() *mcp.Tool {
	title := brand.ToolTitle("Lookup")
	return &mcp.Tool{
		Name:        ToolLookup,
		Title:       title,
		Description: "Direct primary-source lookup for packages (npm/pypi/cargo/go), GitHub repos, DOIs/arXiv papers, Wikipedia summaries, or /llms.txt.",
		InputSchema: json.RawMessage(lookupInputSchema),
		Annotations: toolAnnotations(title, true),
	}
}

func enginesTool() *mcp.Tool {
	title := brand.ToolTitle("Engines")
	return &mcp.Tool{
		Name:        ToolEngines,
		Title:       title,
		Description: "Inspect registered search engines, health, circuit states, key configuration status, and sibling Webtile tools.",
		InputSchema: json.RawMessage(enginesInputSchema),
		Annotations: toolAnnotations(title, false),
	}
}

func toolAnnotations(title string, openWorld bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: new(false),
		OpenWorldHint:   new(openWorld),
	}
}

type toolOutcome struct {
	payload any
	isError bool
}

type toolRunner func(ctx context.Context, raw json.RawMessage) (toolOutcome, error)

func wrapTool(name string, logger *slog.Logger, sn *sessionNotice, fn toolRunner) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (res *mcp.CallToolResult, _ error) {
		defer func() {
			if r := recover(); r != nil {
				logger.ErrorContext(ctx, "mcp tool panicked", "tool", name, "panic", r, "stack", string(debug.Stack()))
				res = failureResult(serr.New(serr.CodeInternal, internalMessage))
			}
		}()

		var args json.RawMessage
		if req != nil && req.Params != nil {
			args = req.Params.Arguments
		}
		out, err := fn(ctx, args)
		if err != nil {
			return failureResult(normalizeToolError(ctx, logger, name, err)), nil
		}

		body, err := marshalCompactJSON(out.payload)
		if err != nil {
			logger.ErrorContext(ctx, "mcp tool marshal failed", "tool", name, "error", err)
			return failureResult(serr.New(serr.CodeInternal, internalMessage)), nil
		}

		result := &mcp.CallToolResult{
			IsError:           out.isError,
			StructuredContent: out.payload,
			Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
		}
		if !result.IsError {
			if text := sn.take(); text != "" {
				result.Content = append(result.Content, &mcp.TextContent{Text: text})
			}
		}
		return result, nil
	}
}

type mcpSearchArgs struct {
	engine.Query
	Detail string `json:"detail,omitempty"`
}

type mcpBatchArgs struct {
	engine.BatchRequest
	Detail string `json:"detail,omitempty"`
}

type compactResultItem struct {
	Rank        int    `json:"rank"`
	URL         string `json:"url"`
	Title       string `json:"title"`
	Snippet     string `json:"snippet"`
	Domain      string `json:"domain"`
	PublishedAt string `json:"publishedAt,omitempty"`
}

type compactSearchResult struct {
	Status            engine.Verdict      `json:"status"`
	Query             string              `json:"query"`
	Results           []compactResultItem `json:"results"`
	Engines           []engine.Telemetry  `json:"engines,omitempty"`
	TotalCandidates   int                 `json:"totalCandidates"`
	Truncated         bool                `json:"truncated,omitempty"`
	SingleEngineEmpty bool                `json:"singleEngineEmpty,omitempty"`
	CacheHit          bool                `json:"cacheHit,omitempty"`
	AgeMs             int64               `json:"ageMs,omitempty"`
	DurationMs        int64               `json:"durationMs"`
}

type compactBatchItemResult struct {
	Index          int                 `json:"index"`
	Query          string              `json:"query"`
	Status         engine.Verdict      `json:"status"`
	Results        []compactResultItem `json:"results,omitempty"`
	FullOutputPath string              `json:"fullOutputPath,omitempty"`
	Engines        []engine.Telemetry  `json:"engines,omitempty"`
	TotalResults   int                 `json:"totalResults"`
	CacheHit       bool                `json:"cacheHit,omitempty"`
	Error          string              `json:"error,omitempty"`
	ErrorCode      string              `json:"errorCode,omitempty"`
}

type compactBatchResult struct {
	Items          []compactBatchItemResult `json:"items"`
	Succeeded      int                      `json:"succeeded"`
	Partial        int                      `json:"partial"`
	Failed         int                      `json:"failed"`
	SpilledToFiles bool                     `json:"spilledToFiles,omitempty"`
	DurationMs     int64                    `json:"durationMs"`
}

func parseDetailMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return detailCompact, nil
	}
	if mode != detailCompact && mode != detailFull {
		return "", serr.New(serr.CodeInvalidRequest, "detail must be compact or full")
	}
	return mode, nil
}

func compactItems(in []engine.ResultItem) []compactResultItem {
	out := make([]compactResultItem, len(in))
	for i, r := range in {
		out[i] = compactResultItem{
			Rank:        r.Rank,
			URL:         r.URL,
			Title:       r.Title,
			Snippet:     r.Snippet,
			Domain:      r.Domain,
			PublishedAt: r.PublishedAt,
		}
	}
	return out
}

func compactDegradedEngines(verdict engine.Verdict, resultCount int, telemetry []engine.Telemetry) []engine.Telemetry {
	if verdict == engine.VerdictOK && resultCount > 0 {
		return nil
	}
	var out []engine.Telemetry
	for _, t := range telemetry {
		if t.Status != engine.StatusOK {
			out = append(out, t)
		}
	}
	if len(out) == 0 && len(telemetry) > 0 && resultCount == 0 {
		return telemetry
	}
	return out
}

func toCompactSearchResult(res engine.SearchResult) compactSearchResult {
	return compactSearchResult{
		Status:            res.Status,
		Query:             res.Query,
		Results:           compactItems(res.Results),
		Engines:           compactDegradedEngines(res.Status, len(res.Results), res.Engines),
		TotalCandidates:   res.TotalCandidates,
		Truncated:         res.Truncated,
		SingleEngineEmpty: res.SingleEngineEmpty,
		CacheHit:          res.CacheHit,
		AgeMs:             res.AgeMs,
		DurationMs:        res.DurationMs,
	}
}

func toCompactBatchResult(res engine.BatchResult) compactBatchResult {
	items := make([]compactBatchItemResult, len(res.Items))
	for i, it := range res.Items {
		items[i] = compactBatchItemResult{
			Index:          it.Index,
			Query:          it.Query,
			Status:         it.Status,
			Results:        compactItems(it.Results),
			FullOutputPath: it.FullOutputPath,
			Engines:        compactDegradedEngines(it.Status, it.TotalResults, it.Engines),
			TotalResults:   it.TotalResults,
			CacheHit:       it.CacheHit,
			Error:          it.Error,
			ErrorCode:      it.ErrorCode,
		}
	}
	return compactBatchResult{
		Items:          items,
		Succeeded:      res.Succeeded,
		Partial:        res.Partial,
		Failed:         res.Failed,
		SpilledToFiles: res.SpilledToFiles,
		DurationMs:     res.DurationMs,
	}
}

func searchHandler(svc engine.Service) toolRunner {
	return func(ctx context.Context, raw json.RawMessage) (toolOutcome, error) {
		if svc == nil {
			return toolOutcome{}, serr.New(serr.CodeInternal, internalMessage)
		}
		var args mcpSearchArgs
		if err := decodeStrictArgs(raw, &args, true); err != nil {
			return toolOutcome{}, err
		}
		detailMode, err := parseDetailMode(args.Detail)
		if err != nil {
			return toolOutcome{}, err
		}
		q := args.Query
		if q.MaxResults == 0 {
			q.MaxResults = mcpDefaultMaxResults
		}
		if q.MaxSnippetChars == 0 && detailMode == detailCompact {
			q.MaxSnippetChars = mcpDefaultSnippetChars
		}
		if err := q.ApplyDefaults(); err != nil {
			return toolOutcome{}, err
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(q.TimeoutMs)*time.Millisecond+toolDeadlineGrace)
		defer cancel()

		res, err := svc.Search(callCtx, q)
		if err != nil {
			return toolOutcome{}, err
		}
		var payload any = res
		if detailMode == detailCompact {
			payload = toCompactSearchResult(res)
		}
		return toolOutcome{
			payload: payload,
			isError: res.Status == engine.VerdictUnavailable,
		}, nil
	}
}

func searchBatchHandler(svc engine.Service) toolRunner {
	return func(ctx context.Context, raw json.RawMessage) (toolOutcome, error) {
		if svc == nil {
			return toolOutcome{}, serr.New(serr.CodeInternal, internalMessage)
		}
		var args mcpBatchArgs
		if err := decodeStrictArgs(raw, &args, true); err != nil {
			return toolOutcome{}, err
		}
		detailMode, err := parseDetailMode(args.Detail)
		if err != nil {
			return toolOutcome{}, err
		}
		req := args.BatchRequest
		if req.MaxTotalChars == 0 {
			req.MaxTotalChars = mcpDefaultBatchMaxChars
		}
		// M4: spillToFiles defaults to true for MCP.
		if err := req.ApplyDefaults(true); err != nil {
			return toolOutcome{}, err
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMs)*time.Millisecond+toolDeadlineGrace)
		defer cancel()

		res, err := svc.SearchBatch(callCtx, req)
		if err != nil {
			return toolOutcome{}, err
		}
		var payload any = res
		if detailMode == detailCompact {
			payload = toCompactBatchResult(res)
		}
		return toolOutcome{
			payload: payload,
			isError: res.Succeeded == 0 && res.Partial == 0 && res.Failed > 0,
		}, nil
	}
}

func lookupHandler(svc engine.Service) toolRunner {
	return func(ctx context.Context, raw json.RawMessage) (toolOutcome, error) {
		if svc == nil {
			return toolOutcome{}, serr.New(serr.CodeInternal, internalMessage)
		}
		var req engine.LookupRequest
		if err := decodeStrictArgs(raw, &req, true); err != nil {
			return toolOutcome{}, err
		}
		if err := req.ApplyDefaults(); err != nil {
			return toolOutcome{}, err
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMs)*time.Millisecond+toolDeadlineGrace)
		defer cancel()

		res, err := svc.Lookup(callCtx, req)
		if err != nil {
			return toolOutcome{}, err
		}
		return toolOutcome{
			payload: res,
			isError: res.Status == engine.LookupStatusUnavailable,
		}, nil
	}
}

func enginesHandler(svc engine.Service) toolRunner {
	return func(ctx context.Context, raw json.RawMessage) (toolOutcome, error) {
		if svc == nil {
			return toolOutcome{}, serr.New(serr.CodeInternal, internalMessage)
		}
		var args enginesArgs
		if err := decodeStrictArgs(raw, &args, false); err != nil {
			return toolOutcome{}, err
		}
		if args.Vertical != "" && !engine.ValidVertical(args.Vertical) {
			return toolOutcome{}, serr.New(serr.CodeInvalidRequest, "invalid vertical: "+string(args.Vertical))
		}
		callCtx, cancel := context.WithTimeout(ctx, defaultEnginesTime)
		defer cancel()

		res, err := svc.Engines(callCtx, args.Vertical)
		if err != nil {
			return toolOutcome{}, err
		}
		return toolOutcome{payload: res}, nil
	}
}

func decodeStrictArgs(raw json.RawMessage, dst any, requireObject bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if requireObject {
			return serr.New(serr.CodeInvalidRequest, "arguments object is required")
		}
		return nil
	}
	if trimmed[0] != '{' {
		return serr.New(serr.CodeInvalidRequest, "arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return serr.New(serr.CodeInvalidRequest, safeDecodeMessage(err))
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return serr.New(serr.CodeInvalidRequest, "arguments must contain a single JSON object")
	}
	return nil
}

func safeDecodeMessage(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field == "" {
			return "arguments have the wrong JSON type"
		}
		if !echoableFieldName(typeErr.Field) {
			return "a field has the wrong JSON type"
		}
		return "field " + typeErr.Field + " has the wrong JSON type"
	}
	if rest, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if name, uErr := strconv.Unquote(rest); uErr == nil && echoableFieldName(name) {
			return "unknown field " + name
		}
		return "unknown field"
	}
	return "arguments are not valid JSON"
}

func echoableFieldName(name string) bool {
	return len(name) <= maxEchoNameBytes && fieldNamePattern.MatchString(name)
}

func normalizeToolError(ctx context.Context, logger *slog.Logger, tool string, err error) *serr.Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		logger.DebugContext(ctx, "mcp tool call cancelled", "tool", tool, "error", err)
		return serr.New(serr.CodeInternal, internalMessage)
	}
	var se *serr.Error
	if errors.As(err, &se) {
		return se
	}
	logger.ErrorContext(ctx, "mcp tool failed", "tool", tool, "error", err)
	return serr.New(serr.CodeInternal, internalMessage)
}

func failureResult(se *serr.Error) *mcp.CallToolResult {
	payload := errorPayload{Code: se.Code, Message: se.Message}
	body, _ := marshalCompactJSON(payload)
	return &mcp.CallToolResult{
		IsError:           true,
		StructuredContent: payload,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
}

func marshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
