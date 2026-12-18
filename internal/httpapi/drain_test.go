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
// arrive, and the stream must end cleanly with io.EOF, not with a connection reset. The second case sends the body 100 ms
// after the headers, which the 250 ms drain still receives.
func TestDrainRefusedBodyDeliversTheRefusal(t *testing.T) {
	t.Parallel()

	// The handler of the delayed case refuses after 150 ms, so the body (sent at 100 ms) is still unread when it returns.
	// Without that pause the server would close before the body arrives, and no reset would be seen on Linux.
	tests := []struct {
		name         string
		bodyDelay    time.Duration
		handlerDelay time.Duration
	}{
		{name: "body sent with the headers", bodyDelay: 0},
		{name: "body sent 100 ms after the headers", bodyDelay: 100 * time.Millisecond, handlerDelay: 150 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			refuse := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(tt.handlerDelay)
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
			headers := "POST /v1/parse HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\n" +
				"Content-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n"
			if _, err := io.WriteString(conn, headers); err != nil {
				t.Fatalf("write headers: %v", err)
			}
			if tt.bodyDelay > 0 {
				time.Sleep(tt.bodyDelay)
			}
			if _, err := io.WriteString(conn, body); err != nil {
				t.Fatalf("write body: %v", err)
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
		})
	}
}

// TestDrainRefusedBodyLeavesAnUnsentExpectContinueBody sends a request with "Expect: 100-continue" and no body, as a client
// does that waits for "100 Continue" before it uploads. The handler returns without reading the body or writing a status.
// The drain must not read the body: a read would make net/http send "100 Continue" and invite the upload. The first status
// line must therefore be the final 200.
func TestDrainRefusedBodyLeavesAnUnsentExpectContinueBody(t *testing.T) {
	t.Parallel()

	ignore := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Handler: DrainRefusedBody(ignore), ReadHeaderTimeout: 10 * time.Second}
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
	headers := "POST /v1/search HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\n" +
		"Content-Length: 4096\r\nExpect: 100-continue\r\n\r\n"
	if _, err := io.WriteString(conn, headers); err != nil {
		t.Fatalf("write headers: %v", err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read the status line: %v", err)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 200 ") {
		t.Fatalf("first status line = %q, want the final 200 and no 100 Continue", status)
	}
}
