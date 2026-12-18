package httpapi

import (
	"io"
	"net/http"
	"strings"
	"time"
)

// drainLimit is the most unread request body that DrainRefusedBody reads after the handler returns.
const drainLimit = 1 << 20

// drainTimeout bounds the read of the unread request body. It is short so that a client that is still sending a large body
// does not hold back the refusal, which is what the 250 ms bound costs.
const drainTimeout = 250 * time.Millisecond

// DrainRefusedBody wraps a handler so that, when the handler returns without reading the request body to its end, the rest
// of the body is drained: at most 1 MiB, and for at most 250 ms. Go's server closes a connection that carries
// "Connection: close" without reading the rest of the body, and a connection closed with unread bytes is reset by the
// kernel. Windows then discards the refusal that is already buffered, so a client sees "connection reset" instead of a 415,
// 403 or 413. A body the handler read to its end is not drained. A body larger than 1 MiB, or one still arriving after
// 250 ms, can still end in a reset. The response is not flushed before the drain, and the read deadline is reset after it.
//
// A request with "Expect: 100-continue" whose body the handler never read is not drained: its client has not sent the
// body, and a read would make net/http send "100 Continue" and invite the upload that the handler did not want.
func DrainRefusedBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body := &eofTrackingBody{ReadCloser: r.Body}
		r.Body = body
		next.ServeHTTP(w, r)
		if body.atEOF || (!body.read && strings.EqualFold(r.Header.Get("Expect"), "100-continue")) {
			return
		}
		// A response writer without read deadlines (for example a test recorder) cannot set one: the drain is then bounded by
		// the 1 MiB limit alone. Errors from both calls are ignored, because the refusal is sent either way.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(drainTimeout))
		_, _ = io.CopyN(io.Discard, body, drainLimit)
		_ = rc.SetReadDeadline(time.Time{})
	})
}

// eofTrackingBody records whether the request body was read, and whether a read reached io.EOF.
type eofTrackingBody struct {
	io.ReadCloser
	read  bool
	atEOF bool
}

// Read reads from the request body and records the read and the end of the body.
func (b *eofTrackingBody) Read(p []byte) (int, error) {
	b.read = true
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.atEOF = true
	}
	return n, err
}
