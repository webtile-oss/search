package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeService struct {
	searchFn  func(context.Context, engine.Query) (engine.SearchResult, error)
	batchFn   func(context.Context, engine.BatchRequest) (engine.BatchResult, error)
	lookupFn  func(context.Context, engine.LookupRequest) (engine.LookupResult, error)
	enginesFn func(context.Context, engine.Vertical) (engine.EnginesResult, error)
}

func (f *fakeService) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	if f.searchFn != nil {
		return f.searchFn(ctx, q)
	}
	return engine.SearchResult{Status: engine.VerdictOK, Query: q.Query}, nil
}

func (f *fakeService) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	if f.batchFn != nil {
		return f.batchFn(ctx, req)
	}
	return engine.BatchResult{Succeeded: len(req.Queries)}, nil
}

func (f *fakeService) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	if f.lookupFn != nil {
		return f.lookupFn(ctx, req)
	}
	return engine.LookupResult{Status: engine.LookupStatusOK, Kind: req.Kind, Target: req.Target, SourceEngine: "npm"}, nil
}

func (f *fakeService) Engines(ctx context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	if f.enginesFn != nil {
		return f.enginesFn(ctx, vertical)
	}
	return engine.EnginesResult{Version: "test", EgressMode: "direct"}, nil
}

func (f *fakeService) Readiness(_ context.Context) engine.ReadinessInfo {
	return engine.ReadinessInfo{Ready: true, Version: "test", EgressMode: "direct"}
}

type staticNotice struct {
	msg   string
	calls atomic.Int32
}

func (n *staticNotice) PendingNotice() string {
	n.calls.Add(1)
	return n.msg
}

func connectInMemory(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestInitializeAndListTools(t *testing.T) {
	t.Parallel()

	cs := connectInMemory(t, New(&fakeService{}, nil))
	info := cs.InitializeResult().ServerInfo
	if info.Name != "webtile-search" {
		t.Fatalf("ServerInfo.Name = %q, want webtile-search", info.Name)
	}
	if info.Title != brand.MCPServerTitle() {
		t.Fatalf("ServerInfo.Title = %q, want %q", info.Title, brand.MCPServerTitle())
	}
	if info.WebsiteURL != brand.SiteURL {
		t.Fatalf("ServerInfo.WebsiteURL = %q, want %q", info.WebsiteURL, brand.SiteURL)
	}

	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(list.Tools) != 4 {
		t.Fatalf("expected exactly 4 tools, got %d", len(list.Tools))
	}

	gotNames := make([]string, 0, len(list.Tools))
	byName := make(map[string]*mcp.Tool, len(list.Tools))
	for _, tl := range list.Tools {
		gotNames = append(gotNames, tl.Name)
		byName[tl.Name] = tl
	}
	slices.Sort(gotNames)
	wantNames := []string{"engines", "lookup", "search", "search_batch"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("tool names = %v, want %v", gotNames, wantNames)
	}

	// Verify closed schemas (additionalProperties: false) and annotations.
	for _, name := range wantNames {
		tl := byName[name]
		schemaMap, ok := tl.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("tool %s InputSchema is %T, want map[string]any", name, tl.InputSchema)
		}
		if ap, ok := schemaMap["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("tool %s schema must set additionalProperties=false, got %v", name, schemaMap["additionalProperties"])
		}
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Fatalf("tool %s missing ReadOnlyHint=true: %+v", name, tl.Annotations)
		}
		if tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
			t.Fatalf("tool %s expected DestructiveHint=false", name)
		}
		wantOpen := name != ToolEngines
		if tl.Annotations.OpenWorldHint == nil || *tl.Annotations.OpenWorldHint != wantOpen {
			t.Fatalf("tool %s OpenWorldHint=%v, want %v", name, tl.Annotations.OpenWorldHint, wantOpen)
		}
	}

	// Verify search_batch.queries items also enforce additionalProperties: false.
	batchSchema := byName[ToolSearchBatch].InputSchema.(map[string]any)
	props := batchSchema["properties"].(map[string]any)
	queriesProp := props["queries"].(map[string]any)
	items := queriesProp["items"].(map[string]any)
	if ap, ok := items["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("search_batch queries.items must set additionalProperties=false, got %v", items["additionalProperties"])
	}
}

func TestCallAllFourToolsAndBatchSpillDefault(t *testing.T) {
	t.Parallel()

	var capturedSpill *bool
	svc := &fakeService{
		searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
			return engine.SearchResult{
				Status: engine.VerdictOK,
				Query:  q.Query,
				Results: []engine.ResultItem{
					{Rank: 1, URL: "https://go.dev", Title: "Go", Domain: "go.dev", Vertical: engine.VerticalCode},
				},
			}, nil
		},
		batchFn: func(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
			capturedSpill = req.SpillToFiles
			return engine.BatchResult{
				Items:          []engine.BatchItemResult{{Index: 0, Query: req.Queries[0].Query, Status: engine.VerdictOK, TotalResults: 1}},
				Succeeded:      1,
				SpilledToFiles: req.SpillToFiles != nil && *req.SpillToFiles,
			}, nil
		},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status:       engine.LookupStatusOK,
				Kind:         req.Kind,
				Target:       req.Target,
				SourceEngine: "npm",
				Title:        "vite",
			}, nil
		},
		enginesFn: func(_ context.Context, v engine.Vertical) (engine.EnginesResult, error) {
			return engine.EnginesResult{
				Version: "1.0.0",
				Engines: []engine.Info{{ID: "github", Tier: engine.TierA, Verticals: []engine.Vertical{v}}},
			}, nil
		},
	}

	cs := connectInMemory(t, New(svc, nil))

	// 1. search
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"golang"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("search failed: err=%v res=%+v", err, res)
	}
	if res.StructuredContent == nil {
		t.Fatal("expected StructuredContent for search")
	}

	// 2. search_batch: spillToFiles must default to true for MCP (M4)
	batchRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearchBatch,
		Arguments: json.RawMessage(`{"queries":[{"query":"rust"},{"query":"go"}]}`),
	})
	if err != nil || batchRes.IsError {
		t.Fatalf("search_batch failed: err=%v res=%+v", err, batchRes)
	}
	if capturedSpill == nil || !*capturedSpill {
		t.Fatalf("expected spillToFiles to default to true in MCP, got %v", capturedSpill)
	}

	// Explicit spillToFiles: false must be honored.
	_, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearchBatch,
		Arguments: json.RawMessage(`{"queries":[{"query":"rust"}],"spillToFiles":false}`),
	})
	if err != nil {
		t.Fatalf("search_batch explicit false failed: %v", err)
	}
	if capturedSpill == nil || *capturedSpill {
		t.Fatalf("expected explicit spillToFiles=false to be honored, got %v", capturedSpill)
	}

	// 3. lookup
	lookupRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolLookup,
		Arguments: json.RawMessage(`{"kind":"package","target":"npm:vite"}`),
	})
	if err != nil || lookupRes.IsError {
		t.Fatalf("lookup failed: err=%v res=%+v", err, lookupRes)
	}

	// 4. engines (empty args allowed)
	engRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: ToolEngines,
	})
	if err != nil || engRes.IsError {
		t.Fatalf("engines failed: err=%v res=%+v", err, engRes)
	}
}

func TestUnavailableSetsIsErrorWithStructuredContent(t *testing.T) {
	t.Parallel()

	svc := &fakeService{
		searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
			return engine.SearchResult{
				Status: engine.VerdictUnavailable,
				Query:  q.Query,
				Engines: []engine.Telemetry{
					{Engine: "ddg", Tier: engine.TierB, Status: engine.StatusBlocked, Reason: "http 202 anomaly"},
				},
			}, nil
		},
		lookupFn: func(_ context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{
				Status:       engine.LookupStatusUnavailable,
				Kind:         req.Kind,
				Target:       req.Target,
				SourceEngine: "llms_txt",
				Hint:         "robots.txt disallows /llms.txt",
			}, nil
		},
	}

	cs := connectInMemory(t, New(svc, nil))

	sRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"blocked query"}`),
	})
	if err != nil {
		t.Fatalf("CallTool search protocol error: %v", err)
	}
	if !sRes.IsError {
		t.Fatal("expected IsError=true when SearchResult.Status == unavailable")
	}
	if sRes.StructuredContent == nil {
		t.Fatal("expected StructuredContent to be populated on unavailable SearchResult")
	}
	scMap, ok := sRes.StructuredContent.(map[string]any)
	if !ok || scMap["status"] != string(engine.VerdictUnavailable) {
		t.Fatalf("unexpected StructuredContent: %#v", sRes.StructuredContent)
	}
	txt, ok := sRes.Content[0].(*mcp.TextContent)
	if !ok || !bytes.Contains([]byte(txt.Text), []byte("http 202 anomaly")) {
		t.Fatalf("expected failure reason in compact JSON text, got %#v", sRes.Content)
	}

	lRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolLookup,
		Arguments: json.RawMessage(`{"kind":"llms_txt","target":"example.com"}`),
	})
	if err != nil {
		t.Fatalf("CallTool lookup protocol error: %v", err)
	}
	if !lRes.IsError {
		t.Fatal("expected IsError=true when LookupResult.Status == unavailable")
	}
	if lRes.StructuredContent == nil {
		t.Fatal("expected StructuredContent on unavailable LookupResult")
	}

	// search_batch sets IsError=true when all items fail (Succeeded==0 && Partial==0 && Failed>0).
	batchSvc := &fakeService{
		batchFn: func(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
			return engine.BatchResult{
				Items: []engine.BatchItemResult{
					{Index: 0, Query: req.Queries[0].Query, Status: engine.VerdictUnavailable, Error: "all engines blocked"},
				},
				Failed: 1,
			}, nil
		},
	}
	bcs := connectInMemory(t, New(batchSvc, nil))
	bRes, err := bcs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearchBatch,
		Arguments: json.RawMessage(`{"queries":[{"query":"blocked"}]}`),
	})
	if err != nil {
		t.Fatalf("CallTool search_batch protocol error: %v", err)
	}
	if !bRes.IsError {
		t.Fatal("expected IsError=true when all search_batch items fail")
	}
	if bRes.StructuredContent == nil {
		t.Fatal("expected StructuredContent on failed search_batch")
	}
}

func TestValidationAndErrorHandling(t *testing.T) {
	t.Parallel()

	svc := &fakeService{
		searchFn: func(_ context.Context, _ engine.Query) (engine.SearchResult, error) {
			return engine.SearchResult{}, errors.New("secret upstream detail")
		},
		lookupFn: func(_ context.Context, _ engine.LookupRequest) (engine.LookupResult, error) {
			return engine.LookupResult{}, serr.New(serr.CodeQueueTimeout, "queue busy")
		},
	}
	cs := connectInMemory(t, New(svc, nil))

	// Unknown field rejected
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"go","bogus":1}`),
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected IsError=true for unknown field, got err=%v res=%+v", err, res)
	}
	sc := res.StructuredContent.(map[string]any)
	if sc["code"] != string(serr.CodeInvalidRequest) {
		t.Fatalf("expected INVALID_REQUEST code, got %v", sc)
	}

	// Non-serr error sanitized
	res2, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"go"}`),
	})
	if err != nil || !res2.IsError {
		t.Fatalf("expected IsError=true, got err=%v res=%+v", err, res2)
	}
	sc2 := res2.StructuredContent.(map[string]any)
	if sc2["code"] != string(serr.CodeInternal) || sc2["message"] != internalMessage {
		t.Fatalf("expected sanitized internal error, got %v", sc2)
	}

	// serr.Error preserved
	res3, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolLookup,
		Arguments: json.RawMessage(`{"kind":"repo","target":"webtile-oss/search"}`),
	})
	if err != nil || !res3.IsError {
		t.Fatalf("expected IsError=true, got err=%v res=%+v", err, res3)
	}
	sc3 := res3.StructuredContent.(map[string]any)
	if sc3["code"] != string(serr.CodeQueueTimeout) || sc3["message"] != "queue busy" {
		t.Fatalf("expected QUEUE_TIMEOUT preserved, got %v", sc3)
	}
}

func TestUpdateNoticeDeliveredOnceOnSuccess(t *testing.T) {
	t.Parallel()

	notice := &staticNotice{msg: "New Webtile product available: webtile-focus"}
	cs := connectInMemory(t, New(&fakeService{}, notice))

	// Failed call must not consume notice.
	failRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":""}`),
	})
	if err != nil || !failRes.IsError {
		t.Fatalf("expected validation error, got err=%v res=%+v", err, failRes)
	}
	if len(failRes.Content) != 1 {
		t.Fatalf("expected 1 content item on error, got %d", len(failRes.Content))
	}

	// First successful call receives notice.
	ok1, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolEngines})
	if err != nil || ok1.IsError {
		t.Fatalf("engines failed: %v", err)
	}
	if len(ok1.Content) != 2 {
		t.Fatalf("expected 2 content items (payload + notice), got %d", len(ok1.Content))
	}
	if ok1.Content[1].(*mcp.TextContent).Text != notice.msg {
		t.Fatalf("unexpected notice text: %q", ok1.Content[1].(*mcp.TextContent).Text)
	}

	// Second successful call does not receive notice again.
	ok2, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolEngines})
	if err != nil || ok2.IsError {
		t.Fatalf("engines 2 failed: %v", err)
	}
	if len(ok2.Content) != 1 {
		t.Fatalf("expected 1 content item on second call, got %d", len(ok2.Content))
	}
}

func TestStreamableHTTPHandlerRoundTrip(t *testing.T) {
	t.Parallel()

	srv := New(&fakeService{}, nil)
	ts := httptest.NewServer(NewStreamableHTTPHandler(srv))
	defer ts.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "http-test", Version: "1.0.0"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatalf("StreamableClientTransport Connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	if cs.InitializeResult().ServerInfo.Name != brand.MCPServerName() {
		t.Fatalf("unexpected ServerInfo.Name: %q", cs.InitializeResult().ServerInfo.Name)
	}
}

func TestCompactDefaultAndFullDetailModes(t *testing.T) {
	t.Parallel()

	var gotMaxResults, gotMaxSnippet, gotBatchMaxChars int
	svc := &fakeService{
		searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
			gotMaxResults = q.MaxResults
			gotMaxSnippet = q.MaxSnippetChars
			return engine.SearchResult{
				Status: engine.VerdictOK,
				Query:  q.Query,
				Routing: engine.RoutingInfo{
					RequestedVertical: engine.VerticalAuto,
					ResolvedVertical:  engine.VerticalWeb,
					SelectedEngines:   []string{"searxng"},
					Reason:            "auto web metasearch",
				},
				Results: []engine.ResultItem{{
					Rank:        1,
					URL:         "https://example.org/doc",
					Title:       "Doc",
					Snippet:     "Summary",
					Domain:      "example.org",
					Vertical:    engine.VerticalWeb,
					Score:       0.42,
					Sources:     []engine.SourceAttribution{{Engine: "searxng", Tier: engine.TierC, Rank: 1}},
					Structured:  map[string]any{"upstreamEngine": "bing"},
					Attribution: "Bing",
				}},
				Engines: []engine.Telemetry{{Engine: "searxng", Tier: engine.TierC, Status: engine.StatusOK, ResultCount: 1}},
			}, nil
		},
		batchFn: func(_ context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
			gotBatchMaxChars = req.MaxTotalChars
			return engine.BatchResult{
				Items:     []engine.BatchItemResult{{Index: 0, Query: req.Queries[0].Query, Status: engine.VerdictOK, TotalResults: 1}},
				Succeeded: 1,
			}, nil
		},
	}

	cs := connectInMemory(t, New(svc, nil))

	// Default MCP search is compact with 5 maxResults, 200 maxSnippetChars, and strips verbose metadata.
	resCompact, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"compact test"}`),
	})
	if err != nil || resCompact.IsError {
		t.Fatalf("compact search failed: err=%v res=%+v", err, resCompact)
	}
	if gotMaxResults != mcpDefaultMaxResults || gotMaxSnippet != mcpDefaultSnippetChars {
		t.Fatalf("MCP compact defaults = (%d, %d), want (%d, %d)", gotMaxResults, gotMaxSnippet, mcpDefaultMaxResults, mcpDefaultSnippetChars)
	}
	compactText := resCompact.Content[0].(*mcp.TextContent).Text
	if bytes.Contains([]byte(compactText), []byte(`"routing"`)) || bytes.Contains([]byte(compactText), []byte(`"structured"`)) || bytes.Contains([]byte(compactText), []byte(`"sources"`)) {
		t.Fatalf("compact response should omit routing/structured/sources, got %s", compactText)
	}

	// Explicit detail:"full" returns complete SearchResult fields.
	resFull, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearch,
		Arguments: json.RawMessage(`{"query":"full test","detail":"full"}`),
	})
	if err != nil || resFull.IsError {
		t.Fatalf("full search failed: err=%v res=%+v", err, resFull)
	}
	fullText := resFull.Content[0].(*mcp.TextContent).Text
	if !bytes.Contains([]byte(fullText), []byte(`"routing"`)) || !bytes.Contains([]byte(fullText), []byte(`"sources"`)) {
		t.Fatalf("full response must retain routing/sources, got %s", fullText)
	}

	// Default MCP search_batch maxTotalChars spills at 16,000 chars.
	_, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      ToolSearchBatch,
		Arguments: json.RawMessage(`{"queries":[{"query":"rust"}]}`),
	})
	if err != nil {
		t.Fatalf("batch search failed: %v", err)
	}
	if gotBatchMaxChars != mcpDefaultBatchMaxChars {
		t.Fatalf("MCP batch default maxTotalChars = %d, want %d", gotBatchMaxChars, mcpDefaultBatchMaxChars)
	}
}
