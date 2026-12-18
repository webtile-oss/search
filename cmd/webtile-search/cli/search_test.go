package cli

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

// encodeUTF16 returns text as UTF-16 in the given byte order, preceded by the byte order mark of that order.
func encodeUTF16(text string, order binary.ByteOrder) []byte {
	out := []byte{0xFF, 0xFE}
	if order == binary.BigEndian {
		out = []byte{0xFE, 0xFF}
	}
	var unit [2]byte
	for _, u := range utf16.Encode([]rune(text)) {
		order.PutUint16(unit[:], u)
		out = append(out, unit[:]...)
	}
	return out
}

// batchQueries returns the query text of each item of req.
func batchQueries(req engine.BatchRequest) []string {
	var out []string
	for _, item := range req.Queries {
		out = append(out, item.Query)
	}
	return out
}

// TestReadBatchInputDecodesTheFileEncodings checks that a batch file written by Windows PowerShell, UTF-16LE or UTF-16BE with
// its byte order mark, yields the queries as text without NUL characters, and that a UTF-8 byte order mark is ignored. The
// same bytes are read from stdin.
func TestReadBatchInputDecodesTheFileEncodings(t *testing.T) {
	t.Parallel()

	lines := "alpha\r\nbeta\r\n"
	object := `{"queries":[{"query":"gamma"}]}`
	tests := []struct {
		name string
		data []byte
		want []string
	}{
		{name: "UTF-16LE lines", data: encodeUTF16(lines, binary.LittleEndian), want: []string{"alpha", "beta"}},
		{name: "UTF-16BE lines", data: encodeUTF16(lines, binary.BigEndian), want: []string{"alpha", "beta"}},
		{name: "UTF-16LE JSON object", data: encodeUTF16(object, binary.LittleEndian), want: []string{"gamma"}},
		{name: "UTF-16BE JSON object", data: encodeUTF16(object, binary.BigEndian), want: []string{"gamma"}},
		{name: "UTF-8 byte order mark", data: append([]byte{0xEF, 0xBB, 0xBF}, lines...), want: []string{"alpha", "beta"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "queries.txt")
			if err := os.WriteFile(path, tt.data, 0o600); err != nil {
				t.Fatal(err)
			}
			fromFile, err := readBatchInput(path, nil)
			if err != nil {
				t.Fatalf("readBatchInput(file): %v", err)
			}
			if got := batchQueries(fromFile); !slices.Equal(got, tt.want) {
				t.Errorf("queries from the file = %q, want %q", got, tt.want)
			}
			fromStdin, err := readBatchInput("-", bytes.NewReader(tt.data))
			if err != nil {
				t.Fatalf("readBatchInput(stdin): %v", err)
			}
			if got := batchQueries(fromStdin); !slices.Equal(got, tt.want) {
				t.Errorf("queries from stdin = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestReadBatchInputRefusesBytesThatAreNotText checks that a batch that still holds NUL bytes, which is UTF-16 without a byte
// order mark, is refused as INVALID_REQUEST before any query is sent, and that an odd number of UTF-16 bytes is refused too.
func TestReadBatchInputRefusesBytesThatAreNotText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{name: "UTF-16LE without a byte order mark", data: []byte("a\x00p\x00p\x00\n"), wantErr: "UTF-16 without a byte order mark; save it as UTF-8"},
		{name: "UTF-16 with an odd byte", data: append(encodeUTF16("alpha", binary.LittleEndian), 0x41), wantErr: "odd number of bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := readBatchInput("-", bytes.NewReader(tt.data))
			if err == nil {
				t.Fatal("readBatchInput returned no error")
			}
			if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
				t.Errorf("error code = %q, want INVALID_REQUEST: %v", code, err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}
