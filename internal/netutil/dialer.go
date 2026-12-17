package netutil

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/search/internal/serr"
)

// ContextDialer dials a network address and honors context cancellation.
type ContextDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// Resolver looks up the IP addresses of a host. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

const (
	defaultAttemptTimeout     = 5 * time.Second
	defaultHappyEyeballsDelay = 250 * time.Millisecond
	ipv6BackoffDuration       = 60 * time.Second
)

// PinnedDialer resolves a host once per DialContext call, validates every address against
// the SSRF policy, and races dual-stack IPv6/IPv4 candidates using RFC 8305 Happy Eyeballs
// (250 ms staggered delay). It never passes a hostname to Base.
type PinnedDialer struct {
	Resolver           Resolver
	Base               ContextDialer
	AllowPrivate       bool
	AttemptTimeout     time.Duration
	HappyEyeballsDelay time.Duration

	ipv6UnreachableUntil atomic.Int64
}

// NewPinnedDialer returns a PinnedDialer with default attempt timeout and RFC 8305 250 ms stagger.
func NewPinnedDialer(resolver Resolver, base ContextDialer, allowPrivate bool) *PinnedDialer {
	return &PinnedDialer{
		Resolver:           resolver,
		Base:               base,
		AllowPrivate:       allowPrivate,
		AttemptTimeout:     defaultAttemptTimeout,
		HappyEyeballsDelay: defaultHappyEyeballsDelay,
	}
}

// DialContext resolves addr once, checks every resolved IP against the SSRF policy unless AllowPrivate
// is set, and races interleaved IPv6/IPv4 candidates using RFC 8305 Happy Eyeballs.
func (d *PinnedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := validateTCPNetwork(network); err != nil {
		return nil, err
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, serr.Wrap(serr.CodeFetchFailed, "split address", err)
	}
	host, err = canonicalDialHost(host)
	if err != nil {
		return nil, err
	}
	if !d.AllowPrivate && IsBlockedHostname(host) {
		return nil, serr.New(serr.CodeSSRFBlocked, "hostname is blocked")
	}

	resolver := d.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := lookupHostIPs(ctx, resolver, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, serr.New(serr.CodeFetchFailed, "host has no addresses")
	}

	if !d.AllowPrivate {
		for _, ip := range ips {
			if IsBlockedIP(ip) {
				return nil, serr.New(serr.CodeSSRFBlocked, "resolved address "+ip.String()+" is not public")
			}
		}
	}

	filtered := familyFilter(ips, network)
	preferV4 := time.Now().UnixNano() < d.ipv6UnreachableUntil.Load()
	candidates := interleaveHappyEyeballsOrder(filtered, preferV4)
	if len(candidates) == 0 {
		return nil, serr.New(serr.CodeFetchFailed, "no addresses for network "+network)
	}

	base := d.Base
	if base == nil {
		base = &net.Dialer{KeepAlive: 30 * time.Second}
	}
	return raceCandidates(ctx, base, network, port, candidates, d.AttemptTimeout, d.HappyEyeballsDelay, func(ip netip.Addr, err error) {
		if ip.Is6() && isNetworkUnreachableErr(err) {
			d.ipv6UnreachableUntil.Store(time.Now().Add(ipv6BackoffDuration).UnixNano())
		}
	})
}

// HostPinnedDialer pins one configured hostname to its startup-resolved IP(s), allowing
// loopback, LAN, or Tailscale addresses strictly for that host without relaxing global SSRF checks (m10).
type HostPinnedDialer struct {
	host               string
	pinned             []netip.Addr
	base               ContextDialer
	attemptTimeout     time.Duration
	happyEyeballsDelay time.Duration
}

// NewHostPinnedDialer resolves host once at construction time using resolver (or net.DefaultResolver
// if nil) and pins the resulting IP addresses for exclusive dialing via base.
func NewHostPinnedDialer(ctx context.Context, host string, resolver Resolver, base ContextDialer) (*HostPinnedDialer, error) {
	norm := normalizeHost(host)
	if norm == "" {
		return nil, serr.New(serr.CodeInvalidRequest, "pinned host must not be empty")
	}
	canon, err := canonicalDialHost(norm)
	if err != nil {
		return nil, err
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := lookupHostIPs(ctx, resolver, canon)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, serr.New(serr.CodeFetchFailed, "pinned host has no addresses")
	}
	if base == nil {
		base = &net.Dialer{KeepAlive: 30 * time.Second}
	}
	unmapped := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		unmapped = append(unmapped, ip.Unmap())
	}
	return &HostPinnedDialer{
		host:               canon,
		pinned:             interleaveHappyEyeballs(unmapped),
		base:               base,
		attemptTimeout:     defaultAttemptTimeout,
		happyEyeballsDelay: defaultHappyEyeballsDelay,
	}, nil
}

// Host returns the normalized host name pinned by this dialer.
func (d *HostPinnedDialer) Host() string {
	return d.host
}

// PinnedIPs returns a copy of the startup-pinned IP addresses.
func (d *HostPinnedDialer) PinnedIPs() []netip.Addr {
	return slices.Clone(d.pinned)
}

// DialContext connects strictly to the pinned host's pre-resolved IP addresses, refusing any other host.
func (d *HostPinnedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := validateTCPNetwork(network); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, serr.Wrap(serr.CodeFetchFailed, "split address", err)
	}
	host, err = canonicalDialHost(normalizeHost(host))
	if err != nil {
		return nil, err
	}
	if host != d.host {
		return nil, serr.New(serr.CodeSSRFBlocked, "host "+host+" does not match pinned host "+d.host)
	}
	candidates := familyFilter(d.pinned, network)
	if len(candidates) == 0 {
		return nil, serr.New(serr.CodeFetchFailed, "no pinned addresses for network "+network)
	}
	return raceCandidates(ctx, d.base, network, port, candidates, d.attemptTimeout, d.happyEyeballsDelay, nil)
}

func validateTCPNetwork(network string) error {
	switch network {
	case "tcp", "tcp4", "tcp6":
		return nil
	default:
		return serr.New(serr.CodeFetchFailed, "unsupported network "+network)
	}
}

func canonicalDialHost(host string) (string, error) {
	canonical, numeric, err := canonicalNumericHost(host)
	if !numeric {
		return host, nil
	}
	if err != nil {
		return "", serr.New(serr.CodeFetchFailed, "host is not a valid IPv4 address")
	}
	return canonical, nil
}

func lookupHostIPs(ctx context.Context, resolver Resolver, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, failure(ctx, "resolve host", err)
	}
	return ips, nil
}

func familyFilter(ips []netip.Addr, network string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		u := ip.Unmap()
		switch {
		case network == "tcp4" && !u.Is4():
			continue
		case network == "tcp6" && !u.Is6():
			continue
		}
		out = append(out, u)
	}
	return out
}

// interleaveHappyEyeballs orders candidates according to RFC 8305 §4, alternating IPv6 and IPv4
// while preserving relative resolver order within each address family.
func interleaveHappyEyeballs(ips []netip.Addr) []netip.Addr {
	return interleaveHappyEyeballsOrder(ips, false)
}

func interleaveHappyEyeballsOrder(ips []netip.Addr, preferV4 bool) []netip.Addr {
	var v6, v4 []netip.Addr
	for _, ip := range ips {
		if ip.Is6() {
			v6 = append(v6, ip)
		} else {
			v4 = append(v4, ip)
		}
	}
	if len(v6) == 0 || len(v4) == 0 {
		return ips
	}
	first, second := v6, v4
	if preferV4 {
		first, second = v4, v6
	}
	out := make([]netip.Addr, 0, len(ips))
	i, j := 0, 0
	for i < len(first) || j < len(second) {
		if i < len(first) {
			out = append(out, first[i])
			i++
		}
		if j < len(second) {
			out = append(out, second[j])
			j++
		}
	}
	return out
}

func isNetworkUnreachableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no route to host") ||
		strings.Contains(msg, "host is unreachable")
}

type dialResult struct {
	conn net.Conn
	err  error
}

// raceCandidates implements RFC 8305 staggered connection racing across candidates with zero leaked
// connections or goroutines.
func raceCandidates(
	ctx context.Context,
	base ContextDialer,
	network string,
	port string,
	candidates []netip.Addr,
	attemptTimeout time.Duration,
	staggerDelay time.Duration,
	onErr func(netip.Addr, error),
) (net.Conn, error) {
	if attemptTimeout <= 0 {
		attemptTimeout = defaultAttemptTimeout
	}
	if staggerDelay <= 0 {
		staggerDelay = defaultHappyEyeballsDelay
	}

	if len(candidates) == 1 {
		if err := ctx.Err(); err != nil {
			return nil, failure(ctx, "dial canceled", err)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		defer cancel()
		conn, err := base.DialContext(attemptCtx, network, net.JoinHostPort(candidates[0].String(), port))
		if err != nil {
			if onErr != nil {
				onErr(candidates[0], err)
			}
			return nil, failure(ctx, "all dial attempts failed", err)
		}
		return conn, nil
	}

	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()

	results := make(chan dialResult, len(candidates))
	var (
		mu       sync.Mutex
		finished bool
	)

	startAttempt := func(ip netip.Addr) {
		target := net.JoinHostPort(ip.String(), port)
		go func() {
			attemptCtx, cancel := context.WithTimeout(raceCtx, attemptTimeout)
			conn, err := base.DialContext(attemptCtx, network, target)
			cancel()

			if err != nil && onErr != nil {
				onErr(ip, err)
			}

			mu.Lock()
			if finished {
				mu.Unlock()
				if conn != nil {
					_ = conn.Close()
				}
				return
			}
			if err == nil {
				finished = true
				results <- dialResult{conn: conn}
				mu.Unlock()
				return
			}
			results <- dialResult{err: err}
			mu.Unlock()
		}()
	}

	started := 0
	completed := 0
	var lastErr error

	startAttempt(candidates[started])
	started++

	timer := time.NewTimer(staggerDelay)
	defer timer.Stop()

	for completed < len(candidates) {
		var timerCh <-chan time.Time
		if started < len(candidates) {
			timerCh = timer.C
		}

		select {
		case <-ctx.Done():
			mu.Lock()
			finished = true
			mu.Unlock()
			cancelRace()
			drainResults(results)
			return nil, failure(ctx, "dial canceled", ctx.Err())

		case <-timerCh:
			if started < len(candidates) {
				startAttempt(candidates[started])
				started++
				if started < len(candidates) {
					timer.Reset(staggerDelay)
				}
			}

		case res := <-results:
			completed++
			if res.conn != nil {
				cancelRace()
				drainResults(results)
				return res.conn, nil
			}
			lastErr = res.err
			// RFC 8305 §5: if the active attempt failed before the delay expired, start the next immediately.
			if started < len(candidates) {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				startAttempt(candidates[started])
				started++
				if started < len(candidates) {
					timer.Reset(staggerDelay)
				}
			}
		}
	}

	return nil, failure(ctx, "all dial attempts failed", lastErr)
}

func drainResults(results <-chan dialResult) {
	for {
		select {
		case res := <-results:
			if res.conn != nil {
				_ = res.conn.Close()
			}
		default:
			return
		}
	}
}

func failure(ctx context.Context, msg string, err error) error {
	var se *serr.Error
	if errors.As(err, &se) {
		return err
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return serr.Wrap(serr.CodeUpstreamTimeout, msg, err)
	}
	return serr.Wrap(serr.CodeFetchFailed, msg, err)
}
