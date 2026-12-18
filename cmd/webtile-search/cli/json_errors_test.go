package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

// decodeOneFailure decodes out as exactly one JSON object and fails the test when anything else follows it.
func decodeOneFailure(t *testing.T, out string) jsonFailure {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	var f jsonFailure
	if err := dec.Decode(&f); err != nil {
		t.Fatalf("stdout is not a JSON object: %v; stdout:\n%s", err, out)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout holds more than one JSON value; stdout:\n%s", out)
	}
	return f
}

// TestJSONCommandsPrintOneFailureObjectAfterTheirFlags checks the failures of the --json commands after their flags were
// parsed: stdout holds exactly one failure object with the wire code and the message without its prefix, and stderr keeps the
// line that the command printed before. Without --json, stdout stays empty.
func TestJSONCommandsPrintOneFailureObjectAfterTheirFlags(t *testing.T) {
	t.Parallel()

	rt := &fakeRuntime{getServiceFn: func(context.Context, config.Config, bool) (engine.Service, func(), error) {
		return nil, nil, serr.New(serr.CodeDaemonUnavailable, "cannot reach the shared daemon")
	}}
	tests := []struct {
		name      string
		args      []string
		wantCode  string
		wantError string
	}{
		{name: "search without a query", args: []string{"search"}, wantCode: "INVALID_REQUEST", wantError: "search requires a query (or - for stdin, or --batch)"},
		{name: "lookup with one argument", args: []string{"lookup", "package"}, wantCode: "INVALID_REQUEST", wantError: "lookup requires <kind> <target> (kinds: package, repo, paper, wiki, llms_txt)"},
		{name: "engines with an invalid vertical", args: []string{"engines", "--vertical", "bogus"}, wantCode: "INVALID_REQUEST", wantError: `invalid vertical "bogus"`},
		{name: "version with a positional argument", args: []string{"version", "extra"}, wantCode: "INVALID_REQUEST", wantError: "version takes no positional arguments"},
		{name: "search when the daemon cannot be reached", args: []string{"search", "golang"}, wantCode: "DAEMON_UNAVAILABLE", wantError: "cannot reach the shared daemon"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			withJSON := slices.Insert(slices.Clone(tt.args), 1, "--json")
			if tt.args[0] == "version" {
				withJSON = []string{"version", "--json", "extra"}
			}
			var out, errOut bytes.Buffer
			if code := Run(context.Background(), withJSON, nil, &out, &errOut, rt); code == ExitOK {
				t.Fatalf("Run(%q) = %d, want a failure", withJSON, code)
			}
			f := decodeOneFailure(t, out.String())
			if f.Success || f.Code != tt.wantCode || f.Error != tt.wantError {
				t.Errorf("failure object = %+v, want success false, code %s, error %q", f, tt.wantCode, tt.wantError)
			}
			if !strings.HasPrefix(errOut.String(), brand.BinaryName+": ") {
				t.Errorf("stderr = %q, want the command's line", errOut.String())
			}

			var plainOut, plainErr bytes.Buffer
			if code := Run(context.Background(), tt.args, nil, &plainOut, &plainErr, rt); code == ExitOK {
				t.Fatalf("Run(%q) without --json = %d, want a failure", tt.args, code)
			}
			if plainOut.Len() != 0 {
				t.Errorf("a failure without --json printed on stdout: %q", plainOut.String())
			}
		})
	}
}
