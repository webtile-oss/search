package netutil

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/serr"
)

type fakeResolver struct {
	mu    sync.Mutex
	calls int
	addrs []netip.Addr
	err   error
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.addrs, nil
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func TestBlockedCIDRParity(t *testing.T) {
	expectedBlocked := []string{
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::/128",
		"::1/128",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"100::/64",
		"2001:db8::/32",
		"fc00::/7",
		"fe80::/10",
		"ff00::/8",
	}

	got := BlockedCIDRs()
	if len(got) != len(expectedBlocked) {
		t.Fatalf("BlockedCIDRs() len = %d, want %d", len(got), len(expectedBlocked))
	}
	for i, want := range expectedBlocked {
		if got[i].String() != want {
			t.Fatalf("BlockedCIDRs()[%d] = %s, want %s", i, got[i].String(), want)
		}
		p := got[i]
		addr := p.Addr()
		if !IsBlockedIP(addr) {
			t.Errorf("IsBlockedIP(%s) = false, want true", addr)
		}
		if addr.Is4() {
			v4Bytes := addr.As4()
			mapped := netip.AddrFrom16([16]byte{
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff,
				v4Bytes[0], v4Bytes[1], v4Bytes[2], v4Bytes[3],
			})
			if !IsBlockedIP(mapped) {
				t.Errorf("IsBlockedIP(IPv4-mapped %s) = false, want true", mapped)
			}
		}
	}

	for _, pub := range []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111"} {
		ip := netip.MustParseAddr(pub)
		if IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = true, want false", pub)
		}
	}
	if !IsBlockedIP(netip.Addr{}) {
		t.Error("IsBlockedIP(invalid) = false, want true")
	}
}

func TestBlockedHostnamesAndNumericIPv4(t *testing.T) {
	for _, host := range []string{
		"", "localhost", "LOCALHOST.", "sub.localhost", "printer.local",
		"metadata.google.internal", "internal", "router.localdomain", "nas.home.arpa",
	} {
		if !IsBlockedHostname(host) {
			t.Errorf("IsBlockedHostname(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"example.com", "api.github.com", "localhost.example.com"} {
		if IsBlockedHostname(host) {
			t.Errorf("IsBlockedHostname(%q) = true, want false", host)
		}
	}

	cases := []struct {
		in      string
		want    string
		numeric bool
		wantErr bool
	}{
		{"0x7f000001", "127.0.0.1", true, false},
		{"2130706433", "127.0.0.1", true, false},
		{"0177.0.0.1", "127.0.0.1", true, false},
		{"127.1", "127.0.0.1", true, false},
		{"1.1.1.1.", "1.1.1.1", true, false},
		{"08.1.1.1", "", true, true},
		{"4294967296", "", true, true},
		{"example.com", "example.com", false, false},
	}
	for _, tc := range cases {
		got, num, err := CanonicalIPv4Host(tc.in)
		if num != tc.numeric || (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("CanonicalIPv4Host(%q) = (%q, %v, %v), want (%q, %v, err=%v)",
				tc.in, got, num, err, tc.want, tc.numeric, tc.wantErr)
		}
	}
}

func TestPinnedDialerDNSRebindingAndNumericSSRF(t *testing.T) {
	// If ANY resolved address is private, the entire dial is rejected with CodeSSRFBlocked.
	res := &fakeResolver{
		addrs: []netip.Addr{
			netip.MustParseAddr("93.184.216.34"),
			netip.MustParseAddr("127.0.0.1"),
		},
	}
	var baseCalled atomic.Bool
	d := NewPinnedDialer(res, dialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
		baseCalled.Store(true)
		return nil, errors.New("should not dial")
	}), false)

	_, err := d.DialContext(context.Background(), "tcp", "rebind.example.com:443")
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
		t.Fatalf("DialContext rebind err = %v, want SSRF_BLOCKED", err)
	}
	if baseCalled.Load() {
		t.Fatal("Base dialer was called despite blocked IP in resolver response")
	}

	// Hex/octal/decimal loopback spellings are canonicalized and blocked without DNS lookup.
	for _, host := range []string{"0x7f000001:80", "2130706433:80", "0177.0.0.1:80", "127.1:80"} {
		res.calls = 0
		_, err := d.DialContext(context.Background(), "tcp", host)
		if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
			t.Errorf("DialContext(%q) = %v, want SSRF_BLOCKED", host, err)
		}
		if res.calls != 0 {
			t.Errorf("DialContext(%q) made %d DNS calls, want 0", host, res.calls)
		}
	}
}

func TestPinnedDialerHappyEyeballs250msRacing(t *testing.T) {
	// IPv6 black-holed (waits on ctx), IPv4 succeeds promptly.
	// Using default 250ms stagger to verify real RFC 8305 timing behavior.
	res := &fakeResolver{
		addrs: []netip.Addr{
			netip.MustParseAddr("2606:4700:4700::1111"),
			netip.MustParseAddr("1.1.1.1"),
		},
	}

	var v6Canceled atomic.Bool
	var dialedAddrs []string
	var mu sync.Mutex
	start := time.Now()

	d := NewPinnedDialer(res, dialFunc(func(ctx context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		dialedAddrs = append(dialedAddrs, addr)
		mu.Unlock()
		if addr == "[2606:4700:4700::1111]:443" {
			<-ctx.Done()
			v6Canceled.Store(true)
			return nil, ctx.Err()
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}), false)
	d.AttemptTimeout = 2 * time.Second

	beforeGoroutines := runtime.NumGoroutine()
	conn, err := d.DialContext(context.Background(), "tcp", "dualstack.example.com:443")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	_ = conn.Close()

	if elapsed < 200*time.Millisecond || elapsed > 1200*time.Millisecond {
		t.Fatalf("Happy Eyeballs elapsed = %v, expected ~250ms", elapsed)
	}
	// Give the canceled IPv6 goroutine a brief moment to observe cancelRace.
	deadline := time.Now().Add(500 * time.Millisecond)
	for !v6Canceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !v6Canceled.Load() {
		t.Fatal("losing IPv6 dial was not canceled after IPv4 won")
	}

	mu.Lock()
	if len(dialedAddrs) != 2 || dialedAddrs[0] != "[2606:4700:4700::1111]:443" || dialedAddrs[1] != "1.1.1.1:443" {
		t.Fatalf("unexpected dial sequence: %v", dialedAddrs)
	}
	mu.Unlock()

	if after := runtime.NumGoroutine(); after > beforeGoroutines+2 {
		t.Logf("goroutines before=%d after=%d", beforeGoroutines, after)
	}
}

func TestPinnedDialerHappyEyeballsEarlyFailureFallback(t *testing.T) {
	// If the first IPv6 candidate fails immediately (e.g. network unreachable),
	// Happy Eyeballs immediately starts IPv4 without waiting 250ms.
	res := &fakeResolver{
		addrs: []netip.Addr{
			netip.MustParseAddr("2606:4700:4700::1111"),
			netip.MustParseAddr("1.1.1.1"),
		},
	}
	d := NewPinnedDialer(res, dialFunc(func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "[2606:4700:4700::1111]:443" {
			return nil, errors.New("network unreachable")
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}), false)

	start := time.Now()
	conn, err := d.DialContext(context.Background(), "tcp", "fastfallback.example.com:443")
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	_ = conn.Close()
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("early failure took %v, expected immediate IPv4 fallback", elapsed)
	}
}

func TestHostAllowed(t *testing.T) {
	allowed := []string{"api.github.com", "*.wikimedia.org"}
	for _, host := range []string{"api.github.com", "API.GITHUB.COM:443", "en.wikimedia.org", "commons.wikimedia.org."} {
		if !HostAllowed(host, allowed) {
			t.Errorf("HostAllowed(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"evil.com", "github.com", "wikimedia.org", "notwikimedia.org", ""} {
		if HostAllowed(host, allowed) {
			t.Errorf("HostAllowed(%q) = true, want false", host)
		}
	}
	if HostAllowed("api.github.com", nil) {
		t.Error("HostAllowed with empty allowlist = true, want false")
	}
}

func TestHostPinnedDialer(t *testing.T) {
	res := &fakeResolver{
		addrs: []netip.Addr{
			netip.MustParseAddr("100.64.10.2"), // Tailscale CGNAT
			netip.MustParseAddr("192.168.1.50"),
		},
	}
	var dialed []string
	base := dialFunc(func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	})

	pd, err := NewHostPinnedDialer(context.Background(), "searx.local", res, base)
	if err != nil {
		t.Fatalf("NewHostPinnedDialer failed: %v", err)
	}
	if res.calls != 1 {
		t.Fatalf("expected 1 startup lookup, got %d", res.calls)
	}

	// Mutating resolver later must not affect pinned IPs (DNS rebinding immune).
	res.addrs = []netip.Addr{netip.MustParseAddr("1.2.3.4")}
	conn, err := pd.DialContext(context.Background(), "tcp", "searx.local:8080")
	if err != nil {
		t.Fatalf("pinned DialContext failed: %v", err)
	}
	_ = conn.Close()
	if res.calls != 1 {
		t.Fatalf("expected no re-resolution during dial, got %d calls", res.calls)
	}
	if len(dialed) != 1 || dialed[0] != "100.64.10.2:8080" {
		t.Fatalf("dialed = %v, want [100.64.10.2:8080]", dialed)
	}

	// Any other host is rejected with SSRF_BLOCKED.
	_, err = pd.DialContext(context.Background(), "tcp", "other.local:8080")
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeSSRFBlocked {
		t.Fatalf("other host err = %v, want SSRF_BLOCKED", err)
	}
}

func TestCachedResolverCoalescingAndCancelSafety(t *testing.T) {
	gate := make(chan struct{})
	var innerCalls atomic.Int32
	inner := &blockingResolver{
		fn: func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
			innerCalls.Add(1)
			select {
			case <-gate:
				return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	now := time.Now()
	cr := newCachedResolver(inner, 8, 10*time.Second, func() time.Time { return now })

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := cr.LookupNetIP(ctx1, "ip", "example.com")
		errCh1 <- err
	}()

	errCh2 := make(chan error, 1)
	go func() {
		addrs, err := cr.LookupNetIP(context.Background(), "ip", "example.com")
		if err == nil && len(addrs) != 1 {
			err = errors.New("unexpected addrs")
		}
		errCh2 <- err
	}()

	// Wait for inner lookup to start.
	for innerCalls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	close(gate)
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 failed after caller 1 canceled: %v", err)
	}
	if innerCalls.Load() != 1 {
		t.Fatalf("expected 1 coalesced lookup, got %d", innerCalls.Load())
	}

	// Second lookup hits cache.
	addrs, err := cr.LookupNetIP(context.Background(), "ip", "example.com")
	if err != nil || len(addrs) != 1 || innerCalls.Load() != 1 {
		t.Fatalf("expected cache hit, got addrs=%v err=%v calls=%d", addrs, err, innerCalls.Load())
	}
}

type blockingResolver struct {
	fn func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (b *blockingResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return b.fn(ctx, network, host)
}
