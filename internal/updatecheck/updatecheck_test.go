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

func TestOffMakesZeroNetworkCalls(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	statePath := SettingPathIn(dir)
	doer := &stubDoer{fn: func(context.Context, engine.HTTPRequest) (engine.HTTPResponse, error) {
		t.Fatal("unexpected outbound HTTP call when mode is off")
		return engine.HTTPResponse{}, nil
	}}

	// An explicit mode="off" in the state file makes no calls.
	if err := WriteState(statePath, StateFile{Mode: ModeOff, ModeVersion: modeVersion}); err != nil {
		t.Fatal(err)
	}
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
	if !strings.Contains(notice, "An update to webtile-search is available with bug fixes and new features.") {
		t.Fatalf("notice missing release update: %q", notice)
	}
	if !strings.Contains(notice, "Webtile Scrape") || !strings.Contains(notice, "Webtile Watch") {
		t.Fatalf("notice missing sibling products: %q", notice)
	}
	// The update offer stays available for a later reminder; the sibling announcement is given once.
	again := n.PendingNotice()
	if !strings.HasPrefix(again, "An update to webtile-search is available") || strings.Contains(again, "Webtile Watch") {
		t.Fatalf("second PendingNotice = %q, want only the update offer", again)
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

// TestDefaultIsOnAndRecordsNoChoice checks that a missing state file means on, that the check runs, and that the state it
// writes records the result without a mode, so nobody's choice is invented.
func TestDefaultIsOnAndRecordsNoChoice(t *testing.T) {
	t.Parallel()
	statePath := SettingPathIn(t.TempDir())
	mode, source, err := ResolveMode("", statePath)
	if err != nil || mode != ModeOn || source != SourceDefault {
		t.Fatalf("ResolveMode without a file = (%q, %q, %v), want on by default", mode, source, err)
	}
	relBody, _ := json.Marshal(githubReleasePayload{TagName: "v0.2.0"})
	doer := &stubDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
		if strings.Contains(req.URL, "releases/latest") {
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: relBody}, nil
		}
		return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
	}}
	n := NewNotifier(Options{StatePath: statePath, CurrentVersion: "v0.1.0", HTTP: doer})
	n.Check(context.Background())
	st, found, err := ReadState(statePath)
	if err != nil || !found || st.Mode != "" || st.LatestVersion != "v0.2.0" {
		t.Fatalf("state after a default check = %+v (found %v, err %v), want no mode and latest v0.2.0", st, found, err)
	}
	if mode, source, _ := ResolveMode("", statePath); mode != ModeOn || source != SourceDefault {
		t.Fatalf("ResolveMode after a default check = (%q, %q), want on by default", mode, source)
	}
	text := n.PendingNotice()
	if strings.ContainsAny(text, "0123456789") || strings.Contains(text, "http") {
		t.Fatalf("notice = %q, want no number and no link", text)
	}
	restarted := NewNotifier(Options{StatePath: statePath, CurrentVersion: "v0.1.0"})
	if restarted.UpdateInstructions() == "" || restarted.PendingNotice() == "" {
		t.Fatal("a session that starts with a newer release recorded gets no instructions or notice")
	}
}
