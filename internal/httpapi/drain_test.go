package httpapi

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDrainRefusedBodyDeliversTheRefusal serves a handler that refuses a request with 415 before it reads the body. The
// client sends the request with Connection: close and a body of a few KiB, as Python's urllib does. The status line must
// arrive, and the stream must end cleanly with io.EOF, not with a connection reset.
func TestDrainRefusedBodyDeliversTheRefusal(t *testing.T) {
	t.Parallel()

	refuse := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
	})
	srv := &http.Server{Handler: DrainRefusedBody(refuse), ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	body := strings.Repeat("x", 4<<10)
	request := "POST /v1/parse HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}

	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read the status line: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 415 ") {
		t.Fatalf("status line = %q, want the 415 refusal", status)
	}
	buf := make([]byte, 4096)
	var readErr error
	for readErr == nil {
		_, readErr = reader.Read(buf)
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("the stream ended with %v, want a clean end (io.EOF)", readErr)
	}
}
