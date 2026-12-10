package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	wgconn "golang.zx2c4.com/wireguard/conn"
	wgdevice "golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const (
	wgKeySize               = 32
	defaultWireGuardMTU     = 1420
	wgMinMTU                = 576
	wgMaxMTU                = 65455
	wgIPv6MinMTU            = 1280
	maxWireGuardConfigBytes = 1 << 20
	wgEndpointLookupTimeout = 10 * time.Second
	wgHandshakeMaxAge       = 180 * time.Second
	wgUTF8BOM               = "\uFEFF"
	wgRedacted              = "(redacted)"
)

type wgKey struct {
	b [wgKeySize]byte
}

func (wgKey) String() string             { return wgRedacted }
func (wgKey) GoString() string           { return wgRedacted }
func (wgKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, wgRedacted) }
func (wgKey) LogValue() slog.Value       { return slog.StringValue(wgRedacted) }
func (k wgKey) uapiHex() string          { return hex.EncodeToString(k.b[:]) }
func (k wgKey) sha256Digest() [32]byte   { return sha256.Sum256(k.b[:]) }
func (k *wgKey) zero()                   { clear(k.b[:]) }

// WGConfig is a parsed wg-quick style WireGuard configuration.
type WGConfig struct {
	PrivateKey wgKey
	Addresses  []netip.Prefix
	DNS        []netip.Addr
	MTU        int
	Peers      []WGPeer
}

// WGPeer is one [Peer] section of a WireGuard configuration.
type WGPeer struct {
	PublicKey           wgKey
	PresharedKey        *wgKey
	Endpoint            string
	AllowedIPs          []netip.Prefix
	PersistentKeepalive uint16
}

type wgSectionKind int

const (
	wgNoSection wgSectionKind = iota
	wgInterfaceSection
	wgPeerSection
)

var wgRepeatableKeys = map[string]bool{
	"address":    true,
	"dns":        true,
	"allowedips": true,
}

type wgParser struct {
	cfg          WGConfig
	kind         wgSectionKind
	sectionLine  int
	seen         map[string]bool
	peer         WGPeer
	haveIface    bool
	peerSections int
}

// ParseWireGuardConfig reads a standard wg-quick style WireGuard configuration from r.
//
// Error messages never contain key material or the value of a key field.
func ParseWireGuardConfig(r io.Reader) (*WGConfig, error) {
	p := &wgParser{cfg: WGConfig{MTU: defaultWireGuardMTU}}
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		text := scanner.Text()
		if lineNo == 1 {
			text = strings.TrimPrefix(text, wgUTF8BOM)
		}
		if i := strings.IndexByte(text, '#'); i >= 0 {
			text = text[:i]
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "[") {
			if err := p.startSection(lineNo, text); err != nil {
				return nil, err
			}
			continue
		}
		key, value, ok := strings.Cut(text, "=")
		if !ok {
			return nil, fmt.Errorf("wireguard config line %d: expected key = value", lineNo)
		}
		if err := p.setKey(lineNo, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read wireguard config: %w", err)
	}
	if err := p.finishSection(); err != nil {
		return nil, err
	}
	if !p.haveIface {
		return nil, errors.New("wireguard config has no [Interface] section")
	}
	if p.peerSections == 0 {
		return nil, errors.New("wireguard config has no [Peer] section")
	}
	return &p.cfg, nil
}

func (p *wgParser) startSection(lineNo int, header string) error {
	if err := p.finishSection(); err != nil {
		return err
	}
	name, ok := strings.CutSuffix(header, "]")
	if !ok {
		return fmt.Errorf("wireguard config line %d: unterminated section header", lineNo)
	}
	name = strings.TrimSpace(strings.TrimPrefix(name, "["))
	switch {
	case strings.EqualFold(name, "Interface"):
		if p.haveIface {
			return fmt.Errorf("wireguard config line %d: duplicate [Interface] section", lineNo)
		}
		p.haveIface = true
		p.kind = wgInterfaceSection
	case strings.EqualFold(name, "Peer"):
		p.peerSections++
		p.kind = wgPeerSection
		p.peer = WGPeer{}
	default:
		return fmt.Errorf("wireguard config line %d: unknown section", lineNo)
	}
	p.sectionLine = lineNo
	p.seen = make(map[string]bool)
	return nil
}

func (p *wgParser) setKey(lineNo int, key, value string) error {
	if p.kind == wgNoSection {
		return fmt.Errorf("wireguard config line %d: key outside a section", lineNo)
	}
	canonical := strings.ToLower(key)
	if p.seen[canonical] && !wgRepeatableKeys[canonical] {
		return fmt.Errorf("wireguard config line %d: duplicate key %s", lineNo, key)
	}
	p.seen[canonical] = true

	if p.kind == wgInterfaceSection {
		return p.setInterfaceKey(lineNo, canonical, key, value)
	}
	return p.setPeerKey(lineNo, canonical, key, value)
}

func (p *wgParser) setInterfaceKey(lineNo int, canonical, key, value string) error {
	switch canonical {
	case "privatekey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.PrivateKey = k
	case "address":
		prefixes, err := parseWGPrefixes(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.Addresses = append(p.cfg.Addresses, prefixes...)
	case "dns":
		addrs, err := parseWGAddrs(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.DNS = append(p.cfg.DNS, addrs...)
	case "mtu":
		mtu, err := strconv.Atoi(value)
		if err != nil || mtu < wgMinMTU || mtu > wgMaxMTU {
			return fmt.Errorf("wireguard config line %d: %s must be an integer from %d to %d", lineNo, key, wgMinMTU, wgMaxMTU)
		}
		p.cfg.MTU = mtu
	default:
		return fmt.Errorf("wireguard config line %d: unknown [Interface] key", lineNo)
	}
	return nil
}

func (p *wgParser) setPeerKey(lineNo int, canonical, key, value string) error {
	switch canonical {
	case "publickey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.PublicKey = k
	case "presharedkey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.PresharedKey = &k
	case "endpoint":
		if err := validateWGEndpoint(value); err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.Endpoint = value
	case "allowedips":
		prefixes, err := parseWGPrefixes(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.AllowedIPs = append(p.peer.AllowedIPs, prefixes...)
	case "persistentkeepalive":
		secs, err := strconv.ParseUint(value, 10, 16)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s must be an integer from 0 to 65535", lineNo, key)
		}
		p.peer.PersistentKeepalive = uint16(secs)
	default:
		return fmt.Errorf("wireguard config line %d: unknown [Peer] key", lineNo)
	}
	return nil
}

func (p *wgParser) finishSection() error {
	switch p.kind {
	case wgInterfaceSection:
		for _, required := range []string{"privatekey", "address", "dns"} {
			if !p.seen[required] {
				return fmt.Errorf("wireguard config [Interface] at line %d is missing %s", p.sectionLine, wgKeyName(required))
			}
		}
		if p.cfg.MTU < wgIPv6MinMTU && wgHasIPv6(p.cfg.Addresses) {
			return fmt.Errorf("wireguard config [Interface] at line %d: MTU must be at least %d when an Address is IPv6", p.sectionLine, wgIPv6MinMTU)
		}
	case wgPeerSection:
		for _, required := range []string{"publickey", "endpoint", "allowedips"} {
			if !p.seen[required] {
				return fmt.Errorf("wireguard config [Peer] at line %d is missing %s", p.sectionLine, wgKeyName(required))
			}
		}
		p.cfg.Peers = append(p.cfg.Peers, p.peer)
	}
	p.kind = wgNoSection
	return nil
}

func wgHasIPv6(prefixes []netip.Prefix) bool {
	for _, prefix := range prefixes {
		if prefix.Addr().Is6() {
			return true
		}
	}
	return false
}

func wgKeyName(canonical string) string {
	names := map[string]string{
		"privatekey": "PrivateKey",
		"address":    "Address",
		"dns":        "DNS",
		"publickey":  "PublicKey",
		"endpoint":   "Endpoint",
		"allowedips": "AllowedIPs",
	}
	return names[canonical]
}

func decodeWGKey(value string) (wgKey, error) {
	var key wgKey
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return key, errors.New("invalid base64 key")
	}
	if len(raw) != wgKeySize {
		return key, fmt.Errorf("key must decode to %d bytes", wgKeySize)
	}
	copy(key.b[:], raw)
	return key, nil
}

func parseWGPrefixes(value string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, item := range strings.Split(value, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, errors.New("invalid CIDR list")
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

func parseWGAddrs(value string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for _, item := range strings.Split(value, ",") {
		addr, err := netip.ParseAddr(strings.TrimSpace(item))
		if err != nil {
			return nil, errors.New("invalid IP address list")
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

func validateWGEndpoint(value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" {
		return errors.New("endpoint must be host:port")
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 {
		return errors.New("endpoint port must be from 1 to 65535")
	}
	return nil
}

// ConfigPermissionError reports that a WireGuard configuration file failed the regular-file,
// permission-mode, or ownership checks. Error messages never contain key material.
type ConfigPermissionError struct {
	Path string
	Err  error
}

// Error returns the underlying permission or file-shape error message.
func (e *ConfigPermissionError) Error() string { return e.Err.Error() }

// Unwrap returns the wrapped error.
func (e *ConfigPermissionError) Unwrap() error { return e.Err }

// EndpointHosts returns the host portion of each peer endpoint without keys or ports.
func (c *WGConfig) EndpointHosts() []string {
	if c == nil {
		return nil
	}
	hosts := make([]string, 0, len(c.Peers))
	for _, p := range c.Peers {
		host, _, err := net.SplitHostPort(p.Endpoint)
		if err != nil {
			hosts = append(hosts, p.Endpoint)
			continue
		}
		hosts = append(hosts, host)
	}
	return hosts
}

// LoadWireGuardConfig reads and parses the WireGuard configuration file at path,
// enforcing regular-file, 1 MiB max size, 0600 mode (Unix), and current-user ownership.
func LoadWireGuardConfig(path string) (*WGConfig, error) {
	cfg, _, err := LoadWireGuardConfigMode(path)
	return cfg, err
}

// LoadWireGuardConfigMode behaves like LoadWireGuardConfig and also returns the verified file mode.
func LoadWireGuardConfigMode(path string) (*WGConfig, os.FileMode, error) {
	if strings.TrimSpace(path) == "" {
		return nil, 0, errors.New("wireguard config path is empty")
	}
	info, err := os.Lstat(path) //nolint:gosec // Caller-configured WireGuard config path; validated below.
	if err != nil {
		return nil, 0, fmt.Errorf("stat wireguard config: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, info.Mode(), &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s must not be a symlink", path),
		}
	}

	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // Operator-chosen WireGuard config file.
	if err != nil {
		return nil, 0, fmt.Errorf("open wireguard config: %w", err)
	}
	defer func() { _ = f.Close() }()

	statInfo, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("stat wireguard config: %w", err)
	}
	mode := statInfo.Mode()
	if !mode.IsRegular() {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s must be a regular file", path),
		}
	}
	if runtime.GOOS != "windows" && mode&0o077 != 0 {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s must be chmod 600, found mode %04o", path, mode.Perm()),
		}
	}
	if err := checkWGFileOwner(statInfo); err != nil {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s: %w", path, err),
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxWireGuardConfigBytes+1))
	if err != nil {
		return nil, mode, fmt.Errorf("read wireguard config %s: %w", path, err)
	}
	if len(data) > maxWireGuardConfigBytes {
		return nil, mode, fmt.Errorf("wireguard config %s exceeds 1 MiB", path)
	}

	cfg, err := ParseWireGuardConfig(bytes.NewReader(data))
	if err != nil {
		return nil, mode, fmt.Errorf("load wireguard config %s: %w", path, err)
	}
	return cfg, mode, nil
}

// WireGuardController implements engine.EgressController and netutil.Resolver over
// a rootless userspace wireguard-go netstack tunnel. It never falls back to the host network.
type WireGuardController struct {
	device    *wgdevice.Device
	tnet      *netstack.Net
	ipcGet    func() (string, error)
	closeOnce sync.Once
}

var _ engine.EgressController = (*WireGuardController)(nil)

// NewWireGuardController starts a userspace WireGuard device for cfg with an in-memory netstack TUN.
func NewWireGuardController(ctx context.Context, cfg *WGConfig, logger *slog.Logger) (*WireGuardController, error) {
	if cfg == nil {
		return nil, errors.New("wireguard config is nil")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	uapi, err := wireGuardUAPI(ctx, cfg)
	cfg.PrivateKey.zero()
	if err != nil {
		return nil, err
	}

	localAddrs := make([]netip.Addr, 0, len(cfg.Addresses))
	for _, prefix := range cfg.Addresses {
		localAddrs = append(localAddrs, prefix.Addr())
	}
	tunDev, tnet, err := netstack.CreateNetTUN(localAddrs, cfg.DNS, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("create netstack tun: %w", err)
	}

	dev := wgdevice.NewDevice(tunDev, wgconn.NewDefaultBind(), wireGuardDeviceLogger(ctx, logger))
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("configure wireguard device: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("bring up wireguard device: %w", err)
	}
	return &WireGuardController{device: dev, tnet: tnet, ipcGet: dev.IpcGet}, nil
}

// Mode returns "wireguard".
func (*WireGuardController) Mode() string {
	return string(config.EgressWireGuard)
}

// Status reports whether the WireGuard tunnel currently has a live handshake.
func (d *WireGuardController) Status(_ context.Context) engine.EgressStatus {
	age, live := d.HandshakeAge()
	detail := "wireguard tunnel awaiting handshake"
	if live {
		detail = fmt.Sprintf("wireguard handshake %s ago", age.Round(time.Second))
	}
	return engine.EgressStatus{
		Mode:    string(config.EgressWireGuard),
		Healthy: live,
		Detail:  detail,
	}
}

// DialContext opens a TCP connection through the WireGuard tunnel, failing closed with
// serr.CodeEgressUnavailable if the tunnel is down.
func (d *WireGuardController) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.tnet.DialContext(ctx, network, addr)
	if err != nil {
		return nil, d.tunnelError(ctx, "dial through wireguard tunnel", err)
	}
	return conn, nil
}

// LookupNetIP resolves host through the tunnel DNS servers.
func (d *WireGuardController) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	if literal, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{literal}
	} else {
		names, lookupErr := d.tnet.LookupContextHost(ctx, host)
		if lookupErr != nil {
			return nil, d.tunnelError(ctx, "resolve through wireguard tunnel", lookupErr)
		}
		for _, name := range names {
			addr, parseErr := netip.ParseAddr(name)
			if parseErr != nil {
				return nil, fmt.Errorf("resolve through wireguard tunnel: unexpected answer %q", name)
			}
			addrs = append(addrs, addr)
		}
	}
	return filterNetwork(network, addrs)
}

// HandshakeAge returns the age of the most recent live peer handshake within wgHandshakeMaxAge.
func (d *WireGuardController) HandshakeAge() (time.Duration, bool) {
	state, err := d.ipcGet()
	if err != nil {
		return 0, false
	}
	return wgLatestHandshake(state, time.Now())
}

// TunnelLive reports whether at least one peer completed a handshake within wgHandshakeMaxAge.
func (d *WireGuardController) TunnelLive() bool {
	_, ok := d.HandshakeAge()
	return ok
}

// Close brings down the WireGuard device and closes the netstack TUN.
func (d *WireGuardController) Close() error {
	d.closeOnce.Do(func() {
		_ = d.device.Down()
		d.device.Close()
	})
	return nil
}

func (d *WireGuardController) tunnelError(ctx context.Context, op string, err error) error {
	ctxErr := ctx.Err()
	if errors.Is(ctxErr, context.Canceled) {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	state, stateErr := d.ipcGet()
	if stateErr != nil || !wgTunnelLive(state, time.Now()) {
		return serr.Wrap(serr.CodeEgressUnavailable, op+" failed", err)
	}
	if ctxErr != nil {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func wireGuardUAPI(ctx context.Context, cfg *WGConfig) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", cfg.PrivateKey.uapiHex())
	for i, peer := range cfg.Peers {
		endpoint, err := resolveWGEndpoint(ctx, peer.Endpoint)
		if err != nil {
			return "", fmt.Errorf("resolve wireguard peer %d endpoint: %w", i+1, err)
		}
		fmt.Fprintf(&b, "public_key=%s\n", peer.PublicKey.uapiHex())
		if peer.PresharedKey != nil {
			fmt.Fprintf(&b, "preshared_key=%s\n", peer.PresharedKey.uapiHex())
		}
		fmt.Fprintf(&b, "endpoint=%s\n", endpoint)
		fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", peer.PersistentKeepalive)
		for _, prefix := range peer.AllowedIPs {
			fmt.Fprintf(&b, "allowed_ip=%s\n", prefix.String())
		}
	}
	return b.String(), nil
}

func resolveWGEndpoint(ctx context.Context, endpoint string) (string, error) {
	return resolveWGEndpointWith(ctx, endpoint, net.DefaultResolver.LookupNetIP)
}

func resolveWGEndpointWith(ctx context.Context, endpoint string, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", errors.New("endpoint must be host:port")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		lookupCtx, cancel := context.WithTimeout(ctx, wgEndpointLookupTimeout)
		defer cancel()
		addrs, lookupErr := lookup(lookupCtx, "ip", host)
		if lookupErr != nil {
			return "", fmt.Errorf("resolve endpoint host: %w", lookupErr)
		}
		if len(addrs) == 0 {
			return "", errors.New("endpoint host has no addresses")
		}
		addr = pickWGEndpointAddr(addrs)
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", errors.New("endpoint port must be from 1 to 65535")
	}
	return netip.AddrPortFrom(addr, uint16(portNum)).String(), nil
}

func pickWGEndpointAddr(addrs []netip.Addr) netip.Addr {
	for _, addr := range addrs {
		if addr.Is4() {
			return addr
		}
	}
	return addrs[0]
}

func wireGuardDeviceLogger(ctx context.Context, logger *slog.Logger) *wgdevice.Logger {
	logf := func(format string, args ...any) {
		if !logger.Enabled(ctx, slog.LevelDebug) {
			return
		}
		logger.Debug(strings.TrimSpace(fmt.Sprintf(format, args...)), "source", "wireguard")
	}
	return &wgdevice.Logger{Verbosef: logf, Errorf: logf}
}

func filterNetwork(network string, addrs []netip.Addr) ([]netip.Addr, error) {
	switch network {
	case "ip":
		return addrs, nil
	case "ip4", "ip6":
		var kept []netip.Addr
		for _, addr := range addrs {
			if (network == "ip4") == addr.Is4() {
				kept = append(kept, addr)
			}
		}
		return kept, nil
	default:
		return nil, fmt.Errorf("unsupported network %q", network)
	}
}

func wgTunnelLive(state string, now time.Time) bool {
	_, ok := wgLatestHandshake(state, now)
	return ok
}

func wgLatestHandshake(state string, now time.Time) (time.Duration, bool) {
	var (
		best    time.Duration
		found   bool
		haveSec bool
		secs    int64
		nsecs   int64
	)
	flush := func() {
		if !haveSec {
			return
		}
		haveSec = false
		if secs <= 0 {
			return
		}
		age := now.Sub(time.Unix(secs, nsecs))
		if age < 0 {
			age = 0
		}
		if age <= wgHandshakeMaxAge && (!found || age < best) {
			best = age
			found = true
		}
	}
	for _, line := range strings.Split(state, "\n") {
		switch {
		case strings.HasPrefix(line, "public_key="):
			flush()
			nsecs = 0
		case strings.HasPrefix(line, "last_handshake_time_sec="):
			flush()
			nsecs = 0
			val, _ := strings.CutPrefix(line, "last_handshake_time_sec=")
			if parsed, err := strconv.ParseInt(val, 10, 64); err == nil {
				secs = parsed
				haveSec = true
			}
		case strings.HasPrefix(line, "last_handshake_time_nsec="):
			val, _ := strings.CutPrefix(line, "last_handshake_time_nsec=")
			if parsed, err := strconv.ParseInt(val, 10, 64); err == nil && parsed >= 0 && parsed < int64(time.Second) {
				nsecs = parsed
			}
		}
	}
	flush()
	return best, found
}

// CheckDuplicateWGKeys scans <configBaseDir>/webtile/*/wg.conf, hashes each parsed PrivateKey
// with SHA-256 in memory without ever logging or returning key material, and returns the sorted
// paths of configs that share an identical PrivateKey with another sibling Webtile product (M7).
func CheckDuplicateWGKeys(configBaseDir string) ([]string, error) {
	if strings.TrimSpace(configBaseDir) == "" {
		return nil, nil
	}
	pattern := filepath.Join(configBaseDir, "webtile", "*", "wg.conf")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("scan wireguard configs: %w", err)
	}
	sort.Strings(matches)

	byHash := make(map[[32]byte][]string)
	for _, path := range matches {
		digest, ok := hashWGConfigPrivateKey(path)
		if !ok {
			continue
		}
		byHash[digest] = append(byHash[digest], path)
	}

	var duplicates []string
	for _, paths := range byHash {
		if len(paths) > 1 {
			duplicates = append(duplicates, paths...)
		}
	}
	sort.Strings(duplicates)
	return duplicates, nil
}

func hashWGConfigPrivateKey(path string) ([32]byte, bool) {
	var zero [32]byte
	info, err := os.Lstat(path) //nolint:gosec // Path produced by CheckDuplicateWGKeys glob under configBaseDir.
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxWireGuardConfigBytes {
		return zero, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // Path validated above and re-checked via f.Stat().
	if err != nil {
		return zero, false
	}
	defer func() { _ = f.Close() }()

	statInfo, err := f.Stat()
	if err != nil || !statInfo.Mode().IsRegular() || statInfo.Size() > maxWireGuardConfigBytes {
		return zero, false
	}
	if runtime.GOOS != "windows" && statInfo.Mode().Perm()&0o077 != 0 {
		return zero, false
	}
	if err := checkWGFileOwner(statInfo); err != nil {
		return zero, false
	}

	data, err := io.ReadAll(io.LimitReader(f, maxWireGuardConfigBytes+1))
	if err != nil || len(data) > maxWireGuardConfigBytes {
		return zero, false
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	inInterface := false
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, wgUTF8BOM)
		}
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inInterface = strings.EqualFold(sec, "Interface")
			continue
		}
		if !inInterface {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "PrivateKey") {
			key, err := decodeWGKey(strings.TrimSpace(v))
			if err != nil {
				return zero, false
			}
			digest := key.sha256Digest()
			key.zero()
			return digest, true
		}
	}
	return zero, false
}
