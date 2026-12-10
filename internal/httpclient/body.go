// Package httpclient implements the Tier A, Tier B, and Tier C outbound HTTP client
// with SSRF-pinned dialing, TLS profile selection, host allowlisting, redirect guards,
// and bounded decompression.
package httpclient

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	zstdMaxWindowBytes = 8 << 20
	maxContentCodings  = 3
)

func readBoundedBody(body io.Reader, contentEncoding string, limit int64) ([]byte, error) {
	decoded, cleanup, err := decodeContent(body, contentEncoding)
	if err != nil {
		return nil, serr.Wrap(serr.CodeFetchFailed, "decode content", err)
	}
	defer cleanup()

	data, err := io.ReadAll(io.LimitReader(decoded, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, serr.New(serr.CodeBodyTooLarge, fmt.Sprintf("decoded body exceeds %d bytes", limit))
	}
	return data, nil
}

func decodeContent(body io.Reader, contentEncoding string) (io.Reader, func(), error) {
	var closers []func()
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	reader := body
	codings := strings.Split(contentEncoding, ",")
	if n := countCodings(codings); n > maxContentCodings {
		return nil, nil, fmt.Errorf("%d content codings exceed limit of %d", n, maxContentCodings)
	}
	for i := len(codings) - 1; i >= 0; i-- {
		coding := strings.ToLower(strings.TrimSpace(codings[i]))
		var err error
		switch coding {
		case "", "identity":
		case "gzip", "x-gzip":
			var gr *gzip.Reader
			gr, err = gzip.NewReader(reader)
			if err == nil {
				closers = append(closers, func() { _ = gr.Close() })
				reader = gr
			}
		case "deflate":
			reader, err = newDeflateReader(reader)
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			var dec *zstd.Decoder
			dec, err = zstd.NewReader(reader, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdMaxWindowBytes))
			if err == nil {
				closers = append(closers, dec.Close)
				reader = dec
			}
		default:
			err = fmt.Errorf("unsupported content coding %q", coding)
		}
		if err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	return reader, cleanup, nil
}

func countCodings(codings []string) int {
	n := 0
	for _, c := range codings {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "", "identity":
		default:
			n++
		}
	}
	return n
}

func newDeflateReader(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(r)
	head, _ := buffered.Peek(2)
	if len(head) == 2 && head[0]&0x0f == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0 {
		zr, err := zlib.NewReader(buffered)
		if err != nil {
			return nil, err
		}
		return zr, nil
	}
	return flate.NewReader(buffered), nil
}

func cloneBodyReader(body []byte) io.Reader {
	if len(body) == 0 {
		return nil
	}
	return bytes.NewReader(body)
}
