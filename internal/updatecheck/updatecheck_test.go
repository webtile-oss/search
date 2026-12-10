package updatecheck

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

type stubDoer struct {
	calls []engine.HTTPRequest
	fn    func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (s *stubDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	s.calls = append(s.calls, req)
	return s.fn(ctx, req)
}

func TestDefaultOffMakesZeroNetworkCalls(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	statePath := SettingPathIn(dir)
	doer := &stubDoer{fn: func(context.Context, engine.HTTPRequest) (engine.HTTPResponse, error) {
		t.Fatal("unexpected outbound HTTP call when mode is off")
		return engine.HTTPResponse{}, nil
	}}

	// Missing state file defaults to off.
	n := NewNotifier(Options{
		StatePath:      statePath,
		CurrentVersion: "v0.1.0",
		HTTP:           doer,
	})
	n.Check(context.Background())
	if got := n.PendingNotice(); got != "" {
		t.Fatalf("PendingNotice = %q, want empty", got)
	}
	if len(doer.calls) != 0 {
		t.Fatalf("calls = %d, want 0", len(doer.calls))
	}

	// Explicit WEBTILE_SEARCH_UPDATE_CHECK=off overrides on state file.
	if err := WriteState(statePath, StateFile{Mode: ModeOn}); err != nil {
		t.Fatal(err)
	}
	n2 := NewNotifier(Options{
		StatePath:      statePath,
		EnvValue:       "off",
		CurrentVersion: "v0.1.0",
		HTTP:           doer,
	})
	n2.Check(context.Background())
	if len(doer.calls) != 0 {
		t.Fatalf("calls with env=off = %d, want 0", len(doer.calls))
	}
}

func TestCheckOnReleaseAndSiblingAnnouncementOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	statePath := SettingPathIn(dir)
	if err := WriteState(statePath, StateFile{Mode: ModeOn}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	relBody, _ := json.Marshal(githubReleasePayload{TagName: "v0.2.0"})
	prodBody := []byte(`{
		"schema_version": 1,
		"products": [
			{"id":"search","title":"Webtile Search","binary":"webtile-search","site_url":"https://webtile.sh/search/","summary":"Search engine"},
			{"id":"scrape","title":"Webtile Scrape","binary":"webtile-scrape","site_url":"https://webtile.sh/scrape/","summary":"Web scraper"},
			{"id":"watch","title":"Webtile Watch","binary":"webtile-watch","site_url":"https://webtile.sh/watch/","summary":"Change monitor"}
		]
	}`)

	doer := &stubDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		switch req.URL {
		case "https://api.github.com/repos/webtile-oss/search/releases/latest":
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: relBody}, nil
		case "https://webtile.sh/products.json":
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: prodBody}, nil
		default:
			return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
		}
	}}

	n := NewNotifier(Options{
		StatePath:      statePath,
		CurrentVersion: "v0.1.0",
		HTTP:           doer,
		Now:            func() time.Time { return now },
	})
	n.Check(context.Background())

	if len(doer.calls) != 2 {
		t.Fatalf("got %d HTTP calls, want 2", len(doer.calls))
	}
	if strings.Join(doer.calls[0].AllowedHosts, ",") != "github.com,api.github.com" {
		t.Fatalf("GitHub AllowedHosts = %v", doer.calls[0].AllowedHosts)
	}
	if strings.Join(doer.calls[1].AllowedHosts, ",") != "webtile.sh" {
		t.Fatalf("products AllowedHosts = %v", doer.calls[1].AllowedHosts)
	}

	notice := n.PendingNotice()
	if !strings.Contains(notice, "0.2.0") {
		t.Fatalf("notice missing release update: %q", notice)
	}
	if !strings.Contains(notice, "Webtile Scrape") || !strings.Contains(notice, "Webtile Watch") {
		t.Fatalf("notice missing sibling products: %q", notice)
	}
	// PendingNotice is one-time.
	if again := n.PendingNotice(); again != "" {
		t.Fatalf("second PendingNotice = %q, want empty", again)
	}

	// Within 24h: zero network calls.
	now = now.Add(23 * time.Hour)
	n.Check(context.Background())
	if len(doer.calls) != 2 {
		t.Fatalf("unexpected call within 24h: %d", len(doer.calls))
	}

	// After 24h: checks again, but already-seen siblings are NOT announced again.
	now = now.Add(2 * time.Hour)
	n2 := NewNotifier(Options{
		StatePath:      statePath,
		CurrentVersion: "v0.2.0",
		HTTP:           doer,
		Now:            func() time.Time { return now },
	})
	n2.Check(context.Background())
	if len(doer.calls) != 4 {
		t.Fatalf("expected second check after 24h, got %d calls", len(doer.calls))
	}
	if got := n2.PendingNotice(); got != "" {
		t.Fatalf("already-seen siblings re-announced: %q", got)
	}

	st, found, err := ReadState(statePath)
	if err != nil || !found {
		t.Fatalf("ReadState: found=%v err=%v", found, err)
	}
	if st.Mode != ModeOn || st.LatestVersion != "v0.2.0" || len(st.SeenProducts) != 2 {
		t.Fatalf("unexpected persisted state: %+v", st)
	}
}

func TestStateSymlinkRefusalAndSetMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := SettingPathIn(dir)
	if err := SetMode(path, ModeOn); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(path, StateFile{
		Mode:          ModeOn,
		LatestVersion: "v0.2.0",
		SeenProducts:  []string{"scrape"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := SetMode(path, ModeOff); err != nil {
		t.Fatal(err)
	}
	st, found, err := ReadState(path)
	if err != nil || !found {
		t.Fatalf("ReadState: found=%v err=%v", found, err)
	}
	if st.Mode != ModeOff || st.LatestVersion != "v0.2.0" || len(st.SeenProducts) != 1 {
		t.Fatalf("SetMode clobbered fields: %+v", st)
	}

	// Symlink refusal.
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{"mode":"on"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(dir, "sym.json")
	if err := os.Symlink(target, sym); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := ReadState(sym); err == nil {
		t.Fatal("ReadState accepted symlink")
	}
	if err := WriteState(sym, StateFile{Mode: ModeOn}); err == nil {
		t.Fatal("WriteState accepted symlink")
	}
	if _, err := RemoveState(sym); err == nil {
		t.Fatal("RemoveState accepted symlink")
	}
}
