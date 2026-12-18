package httpapi

import (
	"io"
	"net/http"
	"strings"
	"time"
)

// drainLimit is the most unread request body that DrainRefusedBody reads after the handler returns.
const drainLimit = 1 << 20

// drainTimeout bounds the read of the unread request body.
const drainTimeout = 2 * time.Second

// DrainRefusedBody wraps a handler so that a request body the handler did not read is drained after the handler returns:
// at most 1 MiB, and for at most 2 s. Go's server closes a connection that carries "Connection: close" without reading the
// rest of the body, and a connection closed with unread bytes is reset by the kernel. Windows then discards the refusal
// that is already buffered, so a client sees "connection reset" instead of a 415, 403 or 413. A body larger than 1 MiB
// still ends in a reset, because the drain stops there. A request with "Expect: 100-continue" is not drained: its client
// waits for a 100 response before it sends the body.
func DrainRefusedBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.Body == nil || r.Body == http.NoBody || strings.EqualFold(r.Header.Get("Expect"), "100-continue") {
			return
		}
		// A controller without read deadlines (for example a test recorder) keeps the default: the drain is bounded by the
		// 1 MiB limit alone, and the server's own timeouts apply.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(drainTimeout))
		_, _ = io.CopyN(io.Discard, r.Body, drainLimit)
	})
}
