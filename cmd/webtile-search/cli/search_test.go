package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/webtile-oss/search/internal/config"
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
		{name: "UTF-16LE with a NUL character", data: encodeUTF16("al\x00pha\n", binary.LittleEndian), wantErr: "NUL characters"},
		{name: "UTF-16BE with a NUL character", data: encodeUTF16("al\x00pha\n", binary.BigEndian), wantErr: "NUL characters"},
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

// TestSearchRejectsMaxResultsOutsideTheRange checks that an explicit --max-results of 0, a negative value or more than 50
// fails with INVALID_REQUEST before any engine is called, and that the edges 1 and 50 are accepted.
func TestSearchRejectsMaxResultsOutsideTheRange(t *testing.T) {
	t.Parallel()

	var calls []int
	rt := &fakeRuntime{getServiceFn: func(context.Context, config.Config, bool) (engine.Service, func(), error) {
		return &fakeService{searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
			calls = append(calls, q.MaxResults)
			return engine.SearchResult{Status: engine.VerdictOK}, nil
		}}, func() {}, nil
	}}

	for _, value := range []string{"0", "-1", "51"} {
		var out, errOut bytes.Buffer
		code := Run(context.Background(), []string{"search", "--json", "--max-results", value, "golang"}, nil, &out, &errOut, rt)
		if code != ExitUsage {
			t.Errorf("--max-results %s: exit %d, want 2; stderr=%s", value, code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "INVALID_REQUEST: maxResults must be between 1 and 50") {
			t.Errorf("--max-results %s: stderr = %q", value, errOut.String())
		}
		if f := decodeOneFailure(t, out.String()); f.Code != "INVALID_REQUEST" || f.Error != "maxResults must be between 1 and 50" {
			t.Errorf("--max-results %s: failure object = %+v", value, f)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("an engine was called for a rejected --max-results: %v", calls)
	}

	for _, value := range []string{"1", "50"} {
		var out, errOut bytes.Buffer
		if code := Run(context.Background(), []string{"search", "--max-results", value, "golang"}, nil, &out, &errOut, rt); code != ExitOK {
			t.Errorf("--max-results %s: exit %d, want 0; stderr=%s", value, code, errOut.String())
		}
	}
	if !slices.Equal(calls, []int{1, 50}) {
		t.Fatalf("MaxResults sent to the engine = %v, want [1 50]", calls)
	}
}

// TestSearchReadsADashDigitTargetAsAFlagWithAHint checks that a target such as -1 is still an undefined flag, with the hint
// about "--" in the message, and that the same target after "--" is a query.
func TestSearchReadsADashDigitTargetAsAFlagWithAHint(t *testing.T) {
	t.Parallel()

	var queries []string
	rt := &fakeRuntime{getServiceFn: func(context.Context, config.Config, bool) (engine.Service, func(), error) {
		return &fakeService{searchFn: func(_ context.Context, q engine.Query) (engine.SearchResult, error) {
			queries = append(queries, q.Query)
			return engine.SearchResult{Status: engine.VerdictOK}, nil
		}}, func() {}, nil
	}}

	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"search", "-1"}, nil, &out, &errOut, rt); code != ExitUsage {
		t.Fatalf("search -1 = %d, want 2; stderr=%s", code, errOut.String())
	}
	if want := `flag provided but not defined: -1; put -- before a target that starts with "-"`; !strings.Contains(errOut.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", errOut.String(), want)
	}

	errOut.Reset()
	if code := Run(context.Background(), []string{"search", "-bogus"}, nil, &out, &errOut, rt); code != ExitUsage {
		t.Fatalf("search -bogus = %d, want 2", code)
	}
	if strings.Contains(errOut.String(), "put --") {
		t.Errorf("an undefined letter flag got the -- hint: %q", errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{"search", "--", "-1"}, nil, &out, &errOut, rt); code != ExitOK {
		t.Fatalf("search -- -1 = %d, want 0; stderr=%s", code, errOut.String())
	}
	if !slices.Equal(queries, []string{"-1"}) {
		t.Fatalf("queries = %q, want [\"-1\"]", queries)
	}
}

// TestReadBatchInputRefusesADirectory checks that a directory given as the batch file is refused as INVALID_REQUEST that
// names the path. On Windows the read of a directory fails with "Incorrect function.", which names no cause.
func TestReadBatchInputRefusesADirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := readBatchInput(dir, nil)
	if err == nil {
		t.Fatal("readBatchInput(directory) returned no error")
	}
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeInvalidRequest {
		t.Errorf("error code = %q, want INVALID_REQUEST: %v", code, err)
	}
	if want := dir + " is a directory"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), want)
	}
}
