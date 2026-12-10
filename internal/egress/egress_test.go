package egress

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/serr"
)

func genTestKey(t *testing.T) string {
	t.Helper()
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf[:])
}

func sampleWGConfig(priv, pub string) string {
	return fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = 10.66.66.2/32
DNS = 1.1.1.1

[Peer]
PublicKey = %s
Endpoint = 198.51.100.1:51820
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 25
`, priv, pub)
}

func TestDirectController(t *testing.T) {
	ctrl, err := NewController(context.Background(), config.Config{Egress: config.EgressDirect}, nil)
	if err != nil {
		t.Fatalf("NewController direct failed: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if ctrl.Mode() != "direct" {
		t.Fatalf("Mode() = %q, want direct", ctrl.Mode())
	}
	st := ctrl.Status(context.Background())
	if !st.Healthy || st.Mode != "direct" {
		t.Fatalf("Status() = %+v, want healthy direct", st)
	}
}

func TestWireGuardConfigParsingAndPermissions(t *testing.T) {
	priv := genTestKey(t)
	pub := genTestKey(t)
	cfgText := sampleWGConfig(priv, pub)

	cfg, err := ParseWireGuardConfig(strings.NewReader(cfgText))
	if err != nil {
		t.Fatalf("ParseWireGuardConfig failed: %v", err)
	}
	if len(cfg.Addresses) != 1 || len(cfg.Peers) != 1 {
		t.Fatalf("unexpected parsed counts: addrs=%d peers=%d", len(cfg.Addresses), len(cfg.Peers))
	}
	if strings.Contains(fmt.Sprintf("%v %#v", cfg.PrivateKey, cfg), priv) {
		t.Fatal("PrivateKey leaked in formatted output")
	}

	// Bad config error must never include secret key material.
	bad := "[Interface]\nPrivateKey = " + priv + "\nAddress = 10.0.0.1/32\n"
	_, err = ParseWireGuardConfig(strings.NewReader(bad))
	if err == nil || strings.Contains(err.Error(), priv) {
		t.Fatalf("expected error without key leak, got %v", err)
	}

	dir := t.TempDir()
	wgPath := filepath.Join(dir, "wg.conf")
	if err := os.WriteFile(wgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	loaded, err := LoadWireGuardConfig(wgPath)
	if err != nil || len(loaded.Peers) != 1 {
		t.Fatalf("LoadWireGuardConfig 0600 failed: %v", err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(wgPath, 0o644); err != nil { //nolint:gosec // Deliberate overly permissive mode to verify 0600 enforcement.
			t.Fatalf("Chmod: %v", err)
		}
		_, err = LoadWireGuardConfig(wgPath)
		var permErr *ConfigPermissionError
		if !errors.As(err, &permErr) {
			t.Fatalf("expected ConfigPermissionError on 0644, got %v", err)
		}

		// NewController with bad mode fails closed with CodeEgressUnavailable.
		_, ctrlErr := NewController(context.Background(), config.Config{
			Egress:       config.EgressWireGuard,
			WGConfigPath: wgPath,
		}, nil)
		if code, ok := serr.CodeOf(ctrlErr); !ok || code != serr.CodeEgressUnavailable {
			t.Fatalf("NewController err = %v, want EGRESS_UNAVAILABLE", ctrlErr)
		}
	}
}

func TestWireGuardTunnelErrorFailClosed(t *testing.T) {
	now := time.Now()
	liveState := fmt.Sprintf("public_key=abc\nlast_handshake_time_sec=%d\nlast_handshake_time_nsec=0\n", now.Add(-10*time.Second).Unix())
	staleState := fmt.Sprintf("public_key=abc\nlast_handshake_time_sec=%d\nlast_handshake_time_nsec=0\n", now.Add(-10*time.Minute).Unix())

	d := &WireGuardController{
		ipcGet: func() (string, error) { return staleState, nil },
	}
	err := d.tunnelError(context.Background(), "dial", errors.New("connect failed"))
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeEgressUnavailable {
		t.Fatalf("stale tunnel err = %v, want EGRESS_UNAVAILABLE", err)
	}

	d.ipcGet = func() (string, error) { return liveState, nil }
	err = d.tunnelError(context.Background(), "dial", errors.New("connection refused"))
	if _, ok := serr.CodeOf(err); ok {
		t.Fatalf("live tunnel destination error should not be wrapped as serr.Error: %v", err)
	}
}

func TestCheckDuplicateWGKeys(t *testing.T) {
	base := t.TempDir()
	sharedPriv := genTestKey(t)
	uniquePriv := genTestKey(t)
	pub := genTestKey(t)

	for _, tc := range []struct {
		product string
		priv    string
	}{
		{"scrape", sharedPriv},
		{"search", sharedPriv},
		{"focus", uniquePriv},
	} {
		dir := filepath.Join(base, "webtile", tc.product)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		p := filepath.Join(dir, "wg.conf")
		if err := os.WriteFile(p, []byte(sampleWGConfig(tc.priv, pub)), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	dups, err := CheckDuplicateWGKeys(base)
	if err != nil {
		t.Fatalf("CheckDuplicateWGKeys failed: %v", err)
	}
	wantA := filepath.Join(base, "webtile", "scrape", "wg.conf")
	wantB := filepath.Join(base, "webtile", "search", "wg.conf")
	if len(dups) != 2 || dups[0] != wantA || dups[1] != wantB {
		t.Fatalf("dups = %v, want [%s %s]", dups, wantA, wantB)
	}
	for _, p := range dups {
		if strings.Contains(p, sharedPriv) {
			t.Fatal("duplicate output leaked private key")
		}
	}

	// Distinct PrivateKeys sharing the exact same [Peer] PublicKey must produce ZERO duplicate warnings.
	peerBase := t.TempDir()
	privA := genTestKey(t)
	privB := genTestKey(t)
	sharedPeerPub := genTestKey(t)
	for _, tc := range []struct {
		product string
		priv    string
	}{
		{"scrape", privA},
		{"search", privB},
	} {
		dir := filepath.Join(peerBase, "webtile", tc.product)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		p := filepath.Join(dir, "wg.conf")
		if err := os.WriteFile(p, []byte(sampleWGConfig(tc.priv, sharedPeerPub)), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	peerDups, err := CheckDuplicateWGKeys(peerBase)
	if err != nil {
		t.Fatalf("CheckDuplicateWGKeys shared peer pub failed: %v", err)
	}
	if len(peerDups) != 0 {
		t.Fatalf("distinct PrivateKeys with shared Peer PublicKey produced false duplicate warnings: %v", peerDups)
	}

	// Verify 0644 files are ignored by hashWGConfigPrivateKey on Unix.
	if runtime.GOOS != "windows" {
		looseDir := t.TempDir()
		for _, product := range []string{"scrape", "search"} {
			dir := filepath.Join(looseDir, "webtile", product)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "wg.conf")
			if err := os.WriteFile(p, []byte(sampleWGConfig(sharedPriv, pub)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o644); err != nil { //nolint:gosec // Deliberate loose permissions to verify rejection.
				t.Fatal(err)
			}
		}
		looseDups, err := CheckDuplicateWGKeys(looseDir)
		if err != nil {
			t.Fatalf("CheckDuplicateWGKeys loose failed: %v", err)
		}
		if len(looseDups) != 0 {
			t.Fatalf("expected 0644 wg.conf files to be ignored, got %v", looseDups)
		}
	}
}

func TestNewWireGuardControllerZerosPrivateKey(t *testing.T) {
	priv := genTestKey(t)
	pub := genTestKey(t)
	cfg, err := ParseWireGuardConfig(strings.NewReader(sampleWGConfig(priv, pub)))
	if err != nil {
		t.Fatal(err)
	}
	ctrl, err := NewWireGuardController(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("NewWireGuardController failed: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	var zeros [32]byte
	if cfg.PrivateKey.b != zeros {
		t.Fatalf("expected cfg.PrivateKey to be zeroed after NewWireGuardController")
	}
}
