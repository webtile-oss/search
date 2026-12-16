package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/search/internal/engine"
)

// syncBuffer is a strings.Builder that several goroutines can write and read.
type syncBuffer struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

const (
	stdioInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"v0.0.1"}}}` + "\n"
	stdioInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	stdioToolsList   = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"
)

// TestRunStdioWritesOnlyJSONRPCFrames serves the tools over io.Pipe streams with a real SDK client, performs initialize,
// tools/list and a tool call, and checks that every line the server wrote is one JSON-RPC message.
func TestRunStdioWritesOnlyJSONRPCFrames(t *testing.T) {
	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	var frames syncBuffer

	served := make(chan error, 1)
	go func() {
		served <- RunStdio(t.Context(), New(&fakeService{}, nil), clientToServerR, io.MultiWriter(serverToClientW, &frames))
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: serverToClientR, Writer: clientToServerW}, nil)
	if err != nil {
		t.Fatalf("client.Connect over stdio: %v", err)
	}
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools over stdio: %v", err)
	}
	if len(list.Tools) != 4 {
		t.Errorf("tools over stdio = %d, want 4", len(list.Tools))
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolEngines, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool over stdio: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool over stdio IsError = true")
	}
	if err := session.Close(); err != nil {
		t.Logf("client Close: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSuffix(frames.String(), "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("server wrote %d frames, want at least 3 responses (initialize, tools/list, tools/call)", len(lines))
	}
	for i, line := range lines {
		var frame struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.JSONRPC != "2.0" {
			t.Errorf("stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}
}

// TestRunStdioAnswersInFlightCallAfterEndOfInput feeds initialize, initialized and a tools/call to a service that takes
// 300 ms, and closes the input at once, as a client does that pipes its requests. RunStdio must still write the
// response to the call before it returns, and stdout must hold only JSON-RPC frames.
func TestRunStdioAnswersInFlightCallAfterEndOfInput(t *testing.T) {
	t.Parallel()

	svc := &fakeService{enginesFn: func(context.Context, engine.Vertical) (engine.EnginesResult, error) {
		time.Sleep(300 * time.Millisecond)
		return engine.EnginesResult{Version: "slow", EgressMode: "direct"}, nil
	}}
	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"engines","arguments":{}}}` + "\n"
	var out syncBuffer
	if err := RunStdio(t.Context(), New(svc, nil), strings.NewReader(stdioInitialize+stdioInitialized+stdioToolsList+call), &out); err != nil {
		t.Fatalf("RunStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("stdout has %d lines, want 3 responses (initialize, tools/list and the call):\n%s", len(lines), out.String())
	}
	ids := make([]int, 0, len(lines))
	var callResult string
	for i, line := range lines {
		var frame struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      int             `json:"id"`
			Result  json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.JSONRPC != "2.0" {
			t.Fatalf("stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
		ids = append(ids, frame.ID)
		if frame.ID == 3 {
			callResult = string(frame.Result)
		}
	}
	if !strings.Contains(callResult, `"slow"`) {
		t.Errorf("response ids = %v, call result = %s, want the result of the slow engines call", ids, callResult)
	}
}

// TestRunStdioEndOfInputWithoutRequestsReturnsAtOnce guards the other side of the drain: with nothing pending, the end of
// input must not wait for the drain timeout.
func TestRunStdioEndOfInputWithoutRequestsReturnsAtOnce(t *testing.T) {
	t.Parallel()

	start := time.Now()
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(stdioInitialize+stdioInitialized), &out); err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("RunStdio took %s with nothing pending, want an immediate return", elapsed)
	}
	if got := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; got != 1 {
		t.Errorf("stdout has %d frames, want 1 (the initialize response):\n%s", got, out.String())
	}
}

// TestRunStdioCancelledCallLogsAtDebugOnly cancels a running call from the client. The server must log the cancelled
// call at debug level only, and must not log an error record.
func TestRunStdioCancelledCallLogsAtDebugOnly(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	svc := &fakeService{enginesFn: func(ctx context.Context, _ engine.Vertical) (engine.EnginesResult, error) {
		close(started)
		<-ctx.Done()
		return engine.EnginesResult{}, ctx.Err()
	}}
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	server := NewWithLogger(svc, nil, logger)

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- RunStdio(t.Context(), server, clientToServerR, serverToClientW)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: serverToClientR, Writer: clientToServerW}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}

	callCtx, cancelCall := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := session.CallTool(callCtx, &mcp.CallToolParams{Name: ToolEngines, Arguments: map[string]any{}})
		callDone <- err
	}()
	<-started
	cancelCall()
	<-callDone

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "mcp tool call cancelled") {
		if time.Now().After(deadline) {
			t.Fatalf("no debug record for the cancelled call; log:\n%s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("cancelled call logged an error record:\n%s", logs.String())
	}

	_ = session.Close()
	_ = clientToServerW.Close()
	if err := <-served; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
}
