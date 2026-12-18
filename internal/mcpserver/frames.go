package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// JSON-RPC error codes for the lines that frameReader answers itself.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
)

// frameChunkSize is the size of each read from the input.
const frameChunkSize = 32 << 10

// jsonSpace holds the bytes that JSON allows around a value. A line may carry them at either end, and frameReader removes them.
const jsonSpace = " \t\r\n"

// frameReader reads newline-delimited JSON-RPC from the client and passes on only the lines that the SDK can read. The SDK
// ends the session on the first frame it cannot decode, so frameReader answers such a line itself with a JSON-RPC error and
// drops it: -32700 Parse error for text that is not JSON, and -32600 Invalid Request for JSON that the SDK would reject. The
// session goes on. A JSON-RPC batch is answered with -32600 as well unless the server has written an initialize result for
// a protocol version that allows batches (see batchesAllowed). Surrounding whitespace and a trailing \r are removed, and
// empty lines are skipped. A line longer than mcp.DefaultMaxLineLength is not checked: frameReader passes it and the rest
// of the input on unchanged, so the SDK reports it as it always did.
type frameReader struct {
	ctx     context.Context
	in      io.Reader
	pending *pendingRequests
	frames  *responseWriter
	chunk   []byte // the buffer that each read from in fills
	line    []byte // the bytes of the line that has not ended yet
	ready   []byte // the checked lines, and the raw input after a long line, that Read gives to the SDK
	// passthrough is set once a line outgrows mcp.DefaultMaxLineLength.
	passthrough bool
	err         error // the error that ended the input; Read returns it once ready is empty
	drained     bool  // whether the wait for the pending requests has run
}

// Read gives the SDK the checked input. When the input has ended and ready is empty, it waits for the pending requests to
// be answered, up to stdinDrainTimeout, before it returns the end of input, so that every line the SDK has read is answered.
func (r *frameReader) Read(p []byte) (int, error) {
	for len(r.ready) == 0 {
		if r.err != nil {
			if !r.drained {
				r.drained = true
				r.pending.wait(r.ctx, stdinDrainTimeout)
			}
			return 0, r.err
		}
		if r.chunk == nil {
			r.chunk = make([]byte, frameChunkSize)
		}
		n, err := r.in.Read(r.chunk)
		r.consume(r.chunk[:n])
		if err != nil {
			r.endInput()
			r.err = err
		}
	}
	n := copy(p, r.ready)
	r.ready = r.ready[n:]
	return n, nil
}

// consume splits data into lines and checks each one.
func (r *frameReader) consume(data []byte) {
	for len(data) > 0 {
		if r.passthrough {
			r.ready = append(r.ready, data...)
			return
		}
		end := bytes.IndexByte(data, '\n')
		piece := data
		if end >= 0 {
			piece = data[:end]
		}
		if len(r.line)+len(piece) > mcp.DefaultMaxLineLength {
			r.passthrough = true
			r.ready = append(r.ready, r.line...)
			r.line = nil
			continue
		}
		r.line = append(r.line, piece...)
		if end < 0 {
			return
		}
		r.endLine()
		data = data[end+1:]
	}
}

// endInput checks the last line when the input ends without a newline.
func (r *frameReader) endInput() {
	if !r.passthrough && len(r.line) > 0 {
		r.endLine()
	}
}

// endLine checks the line that has ended. It queues the line for the SDK, or answers it with an error and drops it.
func (r *frameReader) endLine() {
	line := bytes.Trim(r.line, jsonSpace)
	r.line = r.line[:0]
	if len(line) == 0 {
		return
	}
	if !json.Valid(line) {
		r.reject(nil, codeParseError, "Parse error")
		return
	}
	if line[0] == '[' && !batchesAllowed(r.frames.protocolVersion()) {
		r.reject(nil, codeInvalidRequest, "batch requests are not supported")
		return
	}
	if id, fatal := sessionFatal(line); fatal {
		r.reject(id, codeInvalidRequest, "Invalid Request")
		return
	}
	r.pending.observeRead(line)
	r.ready = append(r.ready, line...)
	r.ready = append(r.ready, '\n')
}

// reject writes a JSON-RPC error response for a line that is not passed on. id is the message's id, or nil for null.
func (r *frameReader) reject(id json.RawMessage, code int, message string) {
	body, err := marshalCompactJSON(rpcErrorFrame{
		JSONRPC: "2.0",
		ID:      id,
		Error:   rpcError{Code: code, Message: message},
	})
	if err != nil {
		// Cannot happen: the frame holds a raw JSON id that json.Valid accepted, and fixed strings.
		return
	}
	// A failed write is not reported here: the SDK writes to the same stream and reports its own failure.
	_, _ = r.frames.writeFrame(append(body, '\n'))
}

// rpcErrorFrame is the JSON-RPC error response that frameReader writes for a line it does not pass on.
type rpcErrorFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   rpcError        `json:"error"`
}

// rpcError is the error object of rpcErrorFrame.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// batchesAllowed reports whether the SDK accepts a JSON-RPC batch on a session that negotiated version. The SDK refuses a
// batch on 2025-06-18 and later by ending the session, and it learns the negotiated version from another goroutine when
// initialize completes, so whether a batch ends the session depends on timing. frameReader therefore passes a batch on only
// when the server has written an initialize result for a version that allows batches; an empty version means that no such
// result has been written yet.
func batchesAllowed(version string) bool {
	return version == "2024-11-05" || version == "2025-03-26"
}

// responseWriter writes the frames of the session to out. The SDK's frames and the error frames of frameReader both go
// through it, one write at a time, so that they never interleave. It removes from pending the requests that each SDK frame
// answers, and it records the protocol version of the initialize result that the server writes.
type responseWriter struct {
	mu      sync.Mutex
	out     io.Writer
	pending *pendingRequests
	// negotiated holds the protocolVersion of the last initialize result written, and is empty before the first one.
	negotiated atomic.Value
}

// protocolVersion returns the protocol version of the initialize result that the server has written, or "" when it has
// written none.
func (w *responseWriter) protocolVersion() string {
	v, _ := w.negotiated.Load().(string)
	return v
}

// Write records the protocol version of an initialize result in p, writes p, and then removes the requests that the
// frames in p answer. The version is recorded before the write, so that a client that has read the result and sends a
// batch finds it known. A response is removed from pending only after it is written, so that the end of input never
// overtakes a response that is still being written.
func (w *responseWriter) Write(p []byte) (int, error) {
	for _, frame := range bytes.Split(p, []byte{'\n'}) {
		if v := initializeResultVersion(frame); v != "" {
			w.negotiated.Store(v)
		}
	}
	n, err := w.writeFrame(p)
	for _, frame := range bytes.Split(p, []byte{'\n'}) {
		w.pending.observeWrite(frame)
	}
	return n, err
}

// writeFrame writes p to out while it holds the lock that orders the writes.
func (w *responseWriter) writeFrame(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// initializeResultVersion returns result.protocolVersion of frame when frame is a response that carries one, as the result
// of initialize does, and "" otherwise.
func initializeResultVersion(frame []byte) string {
	if !bytes.Contains(frame, []byte(`"protocolVersion"`)) {
		return ""
	}
	var resp struct {
		Method string `json:"method"`
		Result *struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(frame, &resp); err != nil || resp.Method != "" || resp.Result == nil {
		return ""
	}
	return resp.Result.ProtocolVersion
}

// sdkMaxDepth is the deepest nesting of objects and arrays that the SDK decodes. It ends the session on a message that
// nests deeper, although encoding/json accepts up to 10000 levels.
const sdkMaxDepth = 1000

// wireFrame is the part of one JSON-RPC object that decides whether the SDK can read it. The fields that the SDK decodes
// into a typed value are checked with the same types.
type wireFrame struct {
	JSONRPC string
	ID      json.RawMessage
	Method  json.RawMessage
}

// decodeWireFrame decodes data, one JSON-RPC object, as the SDK does. The SDK matches field names case-sensitively, while
// encoding/json does not, so the fields are taken from the object by their exact names: an object with "JSONRPC" has no
// "jsonrpc" for the SDK. It fails where the SDK fails: on a value that is not an object, and on a jsonrpc or error field of
// the wrong type.
func decodeWireFrame(data []byte) (wireFrame, error) {
	var frame wireFrame
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return frame, err
	}
	if raw, ok := fields["jsonrpc"]; ok {
		if err := json.Unmarshal(raw, &frame.JSONRPC); err != nil {
			return frame, err
		}
	}
	if raw, ok := fields["error"]; ok {
		if err := checkWireError(raw); err != nil {
			return frame, err
		}
	}
	frame.ID = fields["id"]
	frame.Method = fields["method"]
	return frame, nil
}

// checkWireError fails when the SDK cannot decode raw as the error object of a response: null, or an object whose code is
// an integer and whose message is a string, by their exact names.
func checkWireError(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if code, ok := fields["code"]; ok {
		var v int64
		if err := json.Unmarshal(code, &v); err != nil {
			return err
		}
	}
	if message, ok := fields["message"]; ok {
		var v string
		if err := json.Unmarshal(message, &v); err != nil {
			return err
		}
	}
	return nil
}

// nestedDeeperThan reports whether data, a valid JSON value, nests objects and arrays deeper than limit. It counts the
// brackets outside strings, as the SDK does.
func nestedDeeperThan(data []byte, limit int) bool {
	depth, inString, escaped := 0, false, false
	for _, b := range data {
		if inString {
			switch {
			case escaped:
				escaped = false
			case b == '\\':
				escaped = true
			case b == '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > limit {
				return true
			}
		case '}', ']':
			depth--
		}
	}
	return false
}

// sessionFatal reports whether the SDK would end the session on line, a trimmed valid JSON value, and returns the id to
// answer it with. A value that nests deeper than sdkMaxDepth is fatal. A batch is fatal when it is empty, holds an object
// that the SDK rejects, or holds two requests with the same id, and the batch is then answered with a null id. The SDK's other batch rules are left to the SDK.
func sessionFatal(line []byte) (json.RawMessage, bool) {
	tooDeep := nestedDeeperThan(line, sdkMaxDepth)
	if line[0] != '[' {
		id, fatal := objectFatal(line)
		return id, fatal || tooDeep
	}
	var batch []json.RawMessage
	if err := json.Unmarshal(line, &batch); err != nil || len(batch) == 0 || tooDeep {
		return nil, true
	}
	seen := make(map[string]bool, len(batch))
	for _, item := range batch {
		if _, fatal := objectFatal(item); fatal {
			return nil, true
		}
		frame, err := decodeWireFrame(item)
		if err != nil || len(frame.Method) == 0 {
			continue
		}
		if key, ok := sdkIDKey(frame.ID); ok {
			if seen[key] {
				return nil, true
			}
			seen[key] = true
		}
	}
	return nil, false
}

// sdkIDKey returns the key under which the SDK tracks the id raw of a request: a string id as itself, and a number as the
// int64 that the SDK converts it to, so that 7 and 7.0 are the same request. It reports false for an absent or null id.
// raw must be an id that requestID accepts.
func sdkIDKey(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		return "s" + s, true
	}
	num := json.Number(string(raw))
	if i, err := num.Int64(); err == nil {
		return "n" + strconv.FormatInt(i, 10), true
	}
	f, err := num.Float64()
	if err != nil {
		return "", false
	}
	return "n" + strconv.FormatInt(int64(f), 10), true
}

// objectFatal reports whether the SDK would end the session on data, one JSON-RPC object, and returns the id to answer it
// with: the message's id when the SDK reads it as a valid id, and nil otherwise.
func objectFatal(data []byte) (json.RawMessage, bool) {
	frame, err := decodeWireFrame(data)
	if err != nil {
		return nil, true
	}
	valid, set := requestID(frame.ID)
	var answerID json.RawMessage
	if valid && set {
		answerID = frame.ID
	}
	switch {
	case frame.JSONRPC != "2.0", !valid:
		return answerID, true
	case len(frame.Method) > 0:
		var method string
		return answerID, json.Unmarshal(frame.Method, &method) != nil
	default:
		// A message without a method is a response, and a response needs an id.
		return answerID, !set
	}
}

// requestID reports how the SDK reads the id of a message, which raw holds as JSON. valid is false when the SDK rejects the
// id: anything that is not a string, a number or null, and a number that neither int64 nor float64 holds. set is true when
// the id is a string or a number. When valid is false, set has no meaning.
func requestID(raw json.RawMessage) (valid, set bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return true, false
	}
	if raw[0] == '"' {
		return true, true
	}
	if raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return false, false
	}
	num := json.Number(string(raw))
	if _, err := num.Int64(); err == nil {
		return true, true
	}
	_, err := num.Float64()
	return err == nil, true
}
