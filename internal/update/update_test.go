package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/engine"
)

type stubHTTPDoer struct {
	fn func(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error)
}

func (s stubHTTPDoer) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	return s.fn(ctx, req)
}

func makeTarGz(t *testing.T, entries []struct {
	name     string
	body     []byte
	typeflag byte
	linkname string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o755,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestCompareVersionsAndManaged(t *testing.T) {
	t.Parallel()
	if cmp, ok := CompareVersions("v0.1.0", "v0.2.0"); !ok || cmp != -1 {
		t.Fatalf("CompareVersions(0.1.0, 0.2.0) = (%d, %v)", cmp, ok)
	}
	if cmp, ok := CompareVersions("0.2.0", "v0.2.0"); !ok || cmp != 0 {
		t.Fatalf("CompareVersions(0.2.0, v0.2.0) = (%d, %v)", cmp, ok)
	}
	if cmp, ok := CompareVersions("v1.0.0", "v0.9.9"); !ok || cmp != 1 {
		t.Fatalf("CompareVersions(1.0.0, 0.9.9) = (%d, %v)", cmp, ok)
	}
	if _, ok := CompareVersions("dev", "v0.1.0"); ok {
		t.Fatal("CompareVersions accepted dev")
	}
	if _, ok := CompareVersions("v0.1.0-rc1", "v0.1.0"); ok {
		t.Fatal("CompareVersions accepted prerelease")
	}
	if !IsReleaseVersion("v0.1.0") || IsReleaseVersion("dev") {
		t.Fatal("IsReleaseVersion mismatch")
	}
	if mgr, _ := Managed("/opt/homebrew/Cellar/webtile-search/0.1.0/bin/webtile-search", "darwin"); mgr != "homebrew" {
		t.Fatalf("Managed homebrew = %q", mgr)
	}
	if mgr, _ := Managed(`C:\Users\dev\go\bin\webtile-search.exe`, "windows"); mgr != "go install" {
		t.Fatalf("Managed windows go/bin = %q, want go install", mgr)
	}
	if mgr, _ := Managed("/home/user/.local/bin/webtile-search", "linux"); mgr != "" {
		t.Fatalf("Managed standalone = %q", mgr)
	}
}

func TestCheckLatestAndApplyTarGz(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "webtile-search")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}

	assetName := "webtile-search_0.2.0_linux_amd64.tar.gz"
	archive := makeTarGz(t, []struct {
		name     string
		body     []byte
		typeflag byte
		linkname string
	}{
		{name: "README.md", body: []byte("readme")},
		{name: "webtile-search", body: []byte("new-binary-v0.2.0")},
	})
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(archive), assetName)

	releasePayload, err := json.Marshal(apiRelease{
		TagName: "v0.2.0",
		Assets: []apiAsset{
			{Name: assetName, URL: "https://objects.githubusercontent.com/releases/" + assetName},
			{Name: "checksums.txt", URL: "https://release-assets.githubusercontent.com/releases/checksums.txt"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var seenRequests []engine.HTTPRequest
	client := &Client{
		GOOS:    "linux",
		GOARCH:  "amd64",
		ExePath: exe,
		HTTP: stubHTTPDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			seenRequests = append(seenRequests, req)
			switch req.URL {
			case "https://api.github.com/repos/webtile-oss/search/releases/latest":
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: releasePayload}, nil
			case "https://release-assets.githubusercontent.com/releases/checksums.txt":
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(sums)}, nil
			case "https://objects.githubusercontent.com/releases/" + assetName:
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: archive}, nil
			default:
				return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
			}
		}},
	}

	rel, err := client.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if rel.Tag != "v0.2.0" {
		t.Fatalf("Tag = %q, want v0.2.0", rel.Tag)
	}
	if err := client.Apply(context.Background(), rel); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got, err := os.ReadFile(exe) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary-v0.2.0" {
		t.Fatalf("updated binary = %q, want new-binary-v0.2.0", string(got))
	}

	if len(seenRequests) != 3 {
		t.Fatalf("got %d requests, want 3", len(seenRequests))
	}
	if strings.Join(seenRequests[0].AllowedHosts, ",") != "github.com,api.github.com" {
		t.Fatalf("API AllowedHosts = %v", seenRequests[0].AllowedHosts)
	}
	for i := 1; i < 3; i++ {
		if strings.Join(seenRequests[i].AllowedHosts, ",") != "github.com,objects.githubusercontent.com,release-assets.githubusercontent.com" {
			t.Fatalf("asset AllowedHosts = %v", seenRequests[i].AllowedHosts)
		}
	}
}

func TestApplyZipWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "webtile-search.exe")
	if err := os.WriteFile(exe, []byte("old-exe"), 0o755); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}
	assetName := "webtile-search_0.3.0_windows_amd64.zip"
	archive := makeZip(t, "webtile-search.exe", []byte("new-exe-v0.3.0"))
	sums := fmt.Sprintf("%s  %s\n", sha256Hex(archive), assetName)

	client := &Client{
		GOOS:    "windows",
		GOARCH:  "amd64",
		ExePath: exe,
		HTTP: stubHTTPDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			switch req.URL {
			case "https://github.com/webtile-oss/search/releases/download/v0.3.0/checksums.txt":
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(sums)}, nil
			case "https://github.com/webtile-oss/search/releases/download/v0.3.0/" + assetName:
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: archive}, nil
			default:
				return engine.HTTPResponse{StatusCode: http.StatusNotFound}, nil
			}
		}},
	}
	rel := &Release{
		Tag:          "v0.3.0",
		AssetName:    assetName,
		ArchiveURL:   "https://github.com/webtile-oss/search/releases/download/v0.3.0/" + assetName,
		ChecksumsURL: "https://github.com/webtile-oss/search/releases/download/v0.3.0/checksums.txt",
	}
	if err := client.Apply(context.Background(), rel); err != nil {
		t.Fatalf("Apply windows zip: %v", err)
	}
	got, err := os.ReadFile(exe) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-exe-v0.3.0" {
		t.Fatalf("updated exe = %q", string(got))
	}
}

func TestApplyRejectsChecksumMismatchAndSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	realExe := filepath.Join(dir, "webtile-search")
	if err := os.WriteFile(realExe, []byte("keep-me"), 0o755); err != nil { //nolint:gosec // test file
		t.Fatal(err)
	}

	assetName := "webtile-search_0.2.0_linux_amd64.tar.gz"
	archive := makeTarGz(t, []struct {
		name     string
		body     []byte
		typeflag byte
		linkname string
	}{{name: "webtile-search", body: []byte("tampered")}})
	badSums := fmt.Sprintf("%s  %s\n", strings.Repeat("a", 64), assetName)

	rel := &Release{
		Tag:          "v0.2.0",
		AssetName:    assetName,
		ArchiveURL:   "https://github.com/webtile-oss/search/releases/download/v0.2.0/" + assetName,
		ChecksumsURL: "https://github.com/webtile-oss/search/releases/download/v0.2.0/checksums.txt",
	}
	client := &Client{
		GOOS:    "linux",
		GOARCH:  "amd64",
		ExePath: realExe,
		HTTP: stubHTTPDoer{fn: func(_ context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "checksums.txt") {
				return engine.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(badSums)}, nil
			}
			return engine.HTTPResponse{StatusCode: http.StatusOK, Body: archive}, nil
		}},
	}
	err := client.Apply(context.Background(), rel)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
	got, _ := os.ReadFile(realExe) //nolint:gosec // test file
	if string(got) != "keep-me" {
		t.Fatalf("binary modified on checksum mismatch: %q", string(got))
	}

	if runtime.GOOS != "windows" {
		symExe := filepath.Join(dir, "webtile-search-link")
		if err := os.Symlink(realExe, symExe); err != nil {
			t.Fatal(err)
		}
		symClient := &Client{GOOS: "linux", GOARCH: "amd64", ExePath: symExe, HTTP: client.HTTP}
		err = symClient.Apply(context.Background(), rel)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal, got %v", err)
		}
	}

	dirExe := filepath.Join(dir, "subdir")
	if err := os.Mkdir(dirExe, 0o750); err != nil {
		t.Fatal(err)
	}
	dirClient := &Client{GOOS: "linux", GOARCH: "amd64", ExePath: dirExe, HTTP: client.HTTP}
	err = dirClient.Apply(context.Background(), rel)
	if err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("expected non-regular refusal, got %v", err)
	}
}

func TestArchiveSecurityRejections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cases := []struct {
		name    string
		entries []struct {
			name     string
			body     []byte
			typeflag byte
			linkname string
		}
		wantErr string
	}{
		{
			name: "traversal",
			entries: []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "../webtile-search", body: []byte("x")}},
			wantErr: "escapes",
		},
		{
			name: "symlink",
			entries: []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "webtile-search", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
			wantErr: "link",
		},
		{
			name: "subdir-only",
			entries: []struct {
				name     string
				body     []byte
				typeflag byte
				linkname string
			}{{name: "bin/webtile-search", body: []byte("x")}},
			wantErr: "archive root",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := makeTarGz(t, tc.entries)
			p := filepath.Join(dir, tc.name+".tar.gz")
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(p) //nolint:gosec // test file
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			var out bytes.Buffer
			err = extractBinary(f, "linux", 1024*1024, &out)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("extractBinary = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
