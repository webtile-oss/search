package mcpserver

import (
	"bufio"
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

// stdioFrame is the part of a JSON-RPC response that the malformed-line tests check.
type stdioFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// parseStdioFrames decodes every line that the server wrote, and fails the test on a line that is not a JSON-RPC 2.0 frame.
func parseStdioFrames(t *testing.T, out string) []stdioFrame {
	t.Helper()
	var frames []stdioFrame
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		var f stdioFrame
		if err := json.Unmarshal([]byte(line), &f); err != nil || f.JSONRPC != "2.0" {
			t.Fatalf("stdout line is not a JSON-RPC 2.0 frame: %q", line)
		}
		frames = append(frames, f)
	}
	return frames
}

// TestRunStdioSurvivesMalformedLines feeds the input of the D-MCP design: a line with an invalid escape, and a line that is
// not JSON, between valid requests. The server must answer ids 1, 3 and 4, write one Parse error with a null id per bad line,
// and return nil at the end of input.
func TestRunStdioSurvivesMalformedLines(t *testing.T) {
	t.Parallel()

	input := stdioInitialize + stdioInitialized +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"p":"C:\Users"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n" +
		"not json at all\n" +
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}` + "\n"
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}

	answered := make(map[string]bool)
	parseErrors := 0
	for _, f := range parseStdioFrames(t, out.String()) {
		switch {
		case f.Error != nil && f.Error.Code == -32700 && string(f.ID) == "null" && f.Error.Message == "Parse error":
			parseErrors++
		case f.Error == nil && len(f.Result) > 0:
			answered[string(f.ID)] = true
		default:
			t.Errorf("unexpected frame: id %s, error %+v", f.ID, f.Error)
		}
	}
	if parseErrors != 2 {
		t.Errorf("Parse errors = %d, want 2 (one for each malformed line)", parseErrors)
	}
	for _, id := range []string{"1", "3", "4"} {
		if !answered[id] {
			t.Errorf("no result for id %s; answered ids = %v", id, answered)
		}
	}
	if len(answered) != 3 {
		t.Errorf("answered ids = %v, want exactly 1, 3 and 4", answered)
	}
}

// TestRunStdioAnswersSessionEndingLinesWithInvalidRequest sends a JSON value that the SDK would reject for the session, then
// a valid request. The value must get one -32600 Invalid Request, with its own id when it has a valid one and a null id
// otherwise, and the valid request must still be answered.
func TestRunStdioAnswersSessionEndingLinesWithInvalidRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		line   string
		wantID string
	}{
		{name: "number", line: `123`, wantID: "null"},
		{name: "string", line: `"x"`, wantID: "null"},
		{name: "empty object", line: `{}`, wantID: "null"},
		{name: "no method and no id", line: `{"jsonrpc":"2.0"}`, wantID: "null"},
		{name: "empty batch", line: `[]`, wantID: "null"},
		{name: "batch of a number", line: `[1]`, wantID: "null"},
		{name: "wrong version keeps its id", line: `{"jsonrpc":"1.0","id":5,"method":"tools/list"}`, wantID: "5"},
		{name: "object id", line: `{"jsonrpc":"2.0","id":{"a":1},"method":"tools/list"}`, wantID: "null"},
		{name: "null", line: `null`, wantID: "null"},
		{name: "method that is not a string keeps its id", line: `{"jsonrpc":"2.0","id":6,"method":5}`, wantID: "6"},
		{name: "version key in other case keeps its id", line: `{"JSONRPC":"2.0","id":8,"method":"tools/list"}`, wantID: "8"},
		{name: "nesting deeper than the SDK reads keeps its id", line: `{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{"p":` +
			strings.Repeat("[", 1000) + strings.Repeat("]", 1000) + `}}`, wantID: "9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			input := stdioInitialize + stdioInitialized + tt.line + "\n" +
				`{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n"
			var out syncBuffer
			if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
				t.Fatalf("RunStdio at end of input = %v, want nil", err)
			}
			rejected, answered := 0, false
			for _, f := range parseStdioFrames(t, out.String()) {
				switch {
				case f.Error != nil && f.Error.Code == -32600 && string(f.ID) == tt.wantID:
					rejected++
				case f.Error == nil && string(f.ID) == "3" && len(f.Result) > 0:
					answered = true
				}
			}
			if rejected != 1 {
				t.Errorf("-32600 frames with id %s = %d, want 1; stdout:\n%s", tt.wantID, rejected, out.String())
			}
			if !answered {
				t.Errorf("the valid request after %s was not answered; stdout:\n%s", tt.line, out.String())
			}
		})
	}
}

// TestRunStdioPassesFieldsInOtherCaseToTheSDK sends a response whose error object has a "CODE" of the wrong type. The SDK
// matches field names case-sensitively, so it ignores "CODE" and keeps the session; the line must reach it and must not be
// answered with -32600.
func TestRunStdioPassesFieldsInOtherCaseToTheSDK(t *testing.T) {
	t.Parallel()

	input := stdioInitialize + stdioInitialized +
		`{"jsonrpc":"2.0","id":77,"error":{"CODE":"x","message":"m"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n"
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}
	if strings.Contains(out.String(), "-32600") {
		t.Errorf("a response the SDK reads was answered with -32600; stdout:\n%s", out.String())
	}
	if !strings.Contains(out.String(), `"id":3,"result"`) {
		t.Errorf("the request after the response was not answered; stdout:\n%s", out.String())
	}
}

// TestRunStdioTrimsLineEnds accepts a request that ends in spaces and CRLF, and skips empty lines.
func TestRunStdioTrimsLineEnds(t *testing.T) {
	t.Parallel()

	input := stdioInitialize + stdioInitialized + "\r\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}   ` + "\r\n" +
		"   \n"
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}
	for _, f := range parseStdioFrames(t, out.String()) {
		if f.Error != nil {
			t.Errorf("unexpected error frame for id %s: %+v", f.ID, f.Error)
		}
	}
	if !strings.Contains(out.String(), `"id":3,"result"`) {
		t.Errorf("the request with trailing spaces and CRLF was not answered:\n%s", out.String())
	}
}

// TestRunStdioAnswersTwoMiBLine checks that a valid line of 2 MiB reaches the SDK in full and is answered.
func TestRunStdioAnswersTwoMiBLine(t *testing.T) {
	t.Parallel()

	pad := strings.Repeat("a", 2<<20)
	input := stdioInitialize + stdioInitialized +
		`{"jsonrpc":"2.0","id":5,"method":"ping","params":{"_meta":{"pad":"` + pad + `"}}}` + "\n"
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}
	if !strings.Contains(out.String(), `"id":5,"result"`) {
		t.Errorf("the 2 MiB request was not answered with a result; stdout starts %q", out.String()[:min(len(out.String()), 200)])
	}
}

// TestRunStdioLineBeyondFrameLimitIsNotChecked sends a line past the SDK's frame limit that is not JSON. Such a line is not
// checked, so it must not get a Parse error: the SDK ends the session with its own error, as it did before the checks.
func TestRunStdioLineBeyondFrameLimitIsNotChecked(t *testing.T) {
	t.Parallel()

	long := `{"jsonrpc":"2.0","id":7,"method":"ping","params":{"p":"` + strings.Repeat("a", mcp.DefaultMaxLineLength) + `"}}x` + "\n"
	var out syncBuffer
	err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(stdioInitialize+stdioInitialized+long), &out)
	if err == nil {
		t.Fatal("RunStdio at end of input = nil, want the SDK's frame-size error")
	}
	if strings.Contains(out.String(), "-32700") {
		t.Errorf("a line beyond the frame limit got a Parse error; stdout:\n%s", out.String()[:min(len(out.String()), 300)])
	}
}

// stdioBatch is a valid JSON-RPC batch of two requests.
const stdioBatch = `[{"jsonrpc":"2.0","id":7,"method":"tools/list"},{"jsonrpc":"2.0","id":8,"method":"ping"}]` + "\n"

// stdioInitializeAt returns an initialize request for the protocol version.
func stdioInitializeAt(version string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version +
		`","capabilities":{},"clientInfo":{"name":"stdio-test","version":"v0.0.1"}}}` + "\n"
}

// TestRunStdioRefusesBatchesOnSessionsThatDoNotAllowThem sends a valid batch on sessions whose protocol version does not
// allow batches. The SDK would end such a session, depending on timing, and lose the requests after it. The batch must get
// one -32600 with a null id, its requests must not be answered, and the request after it must be answered. Each case runs
// 50 times to show that the answer does not depend on timing.
func TestRunStdioRefusesBatchesOnSessionsThatDoNotAllowThem(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"2025-06-18", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			input := stdioInitializeAt(version) + stdioInitialized + stdioBatch +
				`{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n"
			for run := range 50 {
				var out syncBuffer
				if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
					t.Fatalf("run %d: RunStdio at end of input = %v, want nil", run, err)
				}
				refused, answered := 0, map[string]bool{}
				for _, f := range parseStdioFrames(t, out.String()) {
					switch {
					case f.Error != nil && f.Error.Code == -32600 && string(f.ID) == "null" &&
						f.Error.Message == "batch requests are not supported":
						refused++
					case f.Error == nil && len(f.Result) > 0:
						answered[string(f.ID)] = true
					}
				}
				if refused != 1 || !answered["1"] || !answered["3"] || answered["7"] || answered["8"] {
					t.Fatalf("run %d: batch refusals = %d (want 1), answered ids = %v (want 1 and 3); stdout:\n%s",
						run, refused, answered, out.String())
				}
			}
		})
	}
}

// TestRunStdioRefusesABatchBeforeTheInitializeResult sends a batch in the same input as an initialize request for
// 2024-11-05, a version that allows batches. The batch is read before the server has written the initialize result, so
// the negotiated version is not known yet and the batch must be refused.
func TestRunStdioRefusesABatchBeforeTheInitializeResult(t *testing.T) {
	t.Parallel()

	input := stdioInitializeAt("2024-11-05") + stdioInitialized + stdioBatch
	var out syncBuffer
	if err := RunStdio(t.Context(), New(&fakeService{}, nil), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}
	if !strings.Contains(out.String(), `"message":"batch requests are not supported"`) {
		t.Fatalf("the batch read before the initialize result was not refused; stdout:\n%s", out.String())
	}
}

// pipedStdio is a RunStdio session over pipes whose initialize has been answered.
type pipedStdio struct {
	in     *io.PipeWriter
	lines  chan string
	served chan error
}

// startPipedStdio starts RunStdio over pipes, sends initialize for version and waits for its result, as a client does
// before it sends anything else.
func startPipedStdio(t *testing.T, version string) *pipedStdio {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &pipedStdio{in: inW, lines: make(chan string, 16), served: make(chan error, 1)}
	go func() {
		p.served <- RunStdio(t.Context(), New(&fakeService{}, nil), inR, outW)
		_ = outW.Close()
	}()
	go func() {
		defer close(p.lines)
		scanner := bufio.NewScanner(outR)
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
	}()
	t.Cleanup(func() { _ = inW.Close() })
	p.send(t, stdioInitializeAt(version))
	if first := <-p.lines; !strings.Contains(first, `"protocolVersion":"`+version+`"`) {
		t.Fatalf("initialize result = %s, want protocolVersion %s", first, version)
	}
	return p
}

// send writes input to the session.
func (p *pipedStdio) send(t *testing.T, input string) {
	t.Helper()
	if _, err := io.WriteString(p.in, input); err != nil {
		t.Fatalf("write to the session: %v", err)
	}
}

// close ends the input and returns what RunStdio returned.
func (p *pipedStdio) close(t *testing.T) error {
	t.Helper()
	if err := p.in.Close(); err != nil {
		t.Fatal(err)
	}
	return <-p.served
}

// TestRunStdioPassesBatchesOnSessionsThatAllowThem negotiates a protocol version that allows batches, waits for the
// initialize result as a client does, and then sends a batch. The SDK must answer it with one batch response that holds
// both results.
func TestRunStdioPassesBatchesOnSessionsThatAllowThem(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"2024-11-05", "2025-03-26"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			session := startPipedStdio(t, version)
			session.send(t, stdioInitialized+stdioBatch)
			batch := <-session.lines
			if err := session.close(t); err != nil {
				t.Fatalf("RunStdio at end of input = %v, want nil", err)
			}
			var responses []stdioFrame
			if err := json.Unmarshal([]byte(batch), &responses); err != nil {
				t.Fatalf("the answer to the batch is not a batch response: %s", batch)
			}
			ids := map[string]bool{}
			for _, f := range responses {
				if f.Error == nil && len(f.Result) > 0 {
					ids[string(f.ID)] = true
				}
			}
			if len(responses) != 2 || !ids["7"] || !ids["8"] {
				t.Fatalf("batch response = %s, want results for ids 7 and 8", batch)
			}
		})
	}
}

// TestRunStdioRefusesABatchWithARepeatedRequestID sends, on a session that allows batches, a batch whose two requests share
// an id (7 and 7.0, which the SDK reads as the same id). The SDK would end the session on it. The batch must get one -32600
// with a null id, and the request after it must be answered.
func TestRunStdioRefusesABatchWithARepeatedRequestID(t *testing.T) {
	t.Parallel()

	session := startPipedStdio(t, "2024-11-05")
	session.send(t, stdioInitialized+
		`[{"jsonrpc":"2.0","id":7,"method":"ping"},{"jsonrpc":"2.0","id":7.0,"method":"ping"}]`+"\n"+
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n")
	refusal := <-session.lines
	answer := <-session.lines
	if err := session.close(t); err != nil {
		t.Fatalf("RunStdio at end of input = %v, want nil", err)
	}
	if refusal != `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}` {
		t.Errorf("answer to the batch = %s, want a -32600 Invalid Request with a null id", refusal)
	}
	if !strings.Contains(answer, `"id":3,"result"`) {
		t.Errorf("answer after the batch = %s, want the result for id 3", answer)
	}
}
