package httpclient

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/egress"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/netutil"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

const (
	defaultMaxBodyBytes = 4 * 1024 * 1024
	defaultMaxRedirects = 3
	dnsCacheTTL         = 30 * time.Second
	idleConnTimeout     = 45 * time.Second
)

// Option configures optional Client dependencies.
type Option func(*options)

type options struct {
	resolver netutil.Resolver
	version  string
	goos     string
}

// WithResolver overrides the DNS resolver used by PinnedDialer and HostPinnedDialer.
func WithResolver(r netutil.Resolver) Option {
	return func(o *options) {
		o.resolver = r
	}
}

// WithVersion overrides the product version string used in Tier A polite User-Agent headers.
func WithVersion(v string) Option {
	return func(o *options) {
		o.version = v
	}
}

// WithGOOS overrides the operating system that the Tier B browser identity reports. The default is the running one.
func WithGOOS(goos string) Option {
	return func(o *options) {
		o.goos = goos
	}
}

// Client executes SSRF-pinned, host-allowlisted, bounded HTTP requests for Tier A, Tier B,
// and Tier C search engines. It satisfies engine.HTTPDoer.
type Client struct {
	cfg             config.Config
	version         string
	defaultMaxBytes int64
	stdSender       sender
	publicStdSender sender
	tierBSender     sender
	tierBIdentity   http.Header
	// tierBMacOSFirefox replaces the configured Chrome Tier B transport for macOSFirefoxHosts. It is nil on every other
	// system and for every other profile.
	tierBMacOSFirefox *tierBRoute
	pinnedSenders     map[string]sender
	pinnedSenderList  []sender
	pinnedHostErrs    map[string]error
	pinnedHostErr     error
}

// tierBRoute is a Tier B transport together with the browser identity that goes with its TLS profile.
type tierBRoute struct {
	sender   sender
	identity http.Header
}

// macOSFirefoxHosts are the Tier B hosts that are reached with the Firefox TLS profile on macOS when the Chrome profile is
// configured. On macOS, DuckDuckGo's HTML endpoint has answered the Chrome profile with its anomaly page (HTTP 202) and
// accepted the Firefox one, so the default engine request goes out with the profile that is accepted. A configured Firefox
// or std profile is used as configured, and so is an explicit Chrome profile on every other system.
var macOSFirefoxHosts = []string{"html.duckduckgo.com"}

type forcePublicOnlyKey struct{}

// WithForcePublicOnly marks ctx so Client.Do enforces a public-only PinnedDialer (AllowPrivate=false)
// regardless of global cfg.AllowPrivate.
func WithForcePublicOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, forcePublicOnlyKey{}, true)
}

func isForcePublicOnly(ctx context.Context) bool {
	v, _ := ctx.Value(forcePublicOnlyKey{}).(bool)
	return v
}

var _ engine.HTTPDoer = (*Client)(nil)

// New constructs a Client configured by cfg and egressCtrl using a background context.
func New(cfg config.Config, egressCtrl engine.EgressController, opts ...Option) (*Client, error) {
	return NewContext(context.Background(), cfg, egressCtrl, opts...)
}

// NewContext constructs a Client configured by cfg and egressCtrl, honoring ctx for initial pinned-host resolution.
func NewContext(ctx context.Context, cfg config.Config, egressCtrl engine.EgressController, opts ...Option) (*Client, error) {
	if egressCtrl == nil {
		egressCtrl = egress.NewDirectController()
	}
	o := options{version: version.Version, goos: runtime.GOOS}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	var baseResolver netutil.Resolver = net.DefaultResolver
	if o.resolver != nil {
		baseResolver = o.resolver
	} else if wgRes, ok := egressCtrl.(netutil.Resolver); ok {
		baseResolver = wgRes
	}
	cachedResolver := netutil.NewCachedResolver(baseResolver, cfg.DNSCacheEntries, dnsCacheTTL)
	pinnedDialer := netutil.NewPinnedDialer(cachedResolver, egressCtrl, cfg.AllowPrivate)

	stdS := newStdSender(pinnedDialer)
	publicStdS := stdS
	if cfg.AllowPrivate {
		publicDialer := netutil.NewPinnedDialer(cachedResolver, egressCtrl, false)
		publicStdS = newStdSender(publicDialer)
	}

	var tierBS sender
	var tierBIdent http.Header
	var macOSFirefox *tierBRoute
	switch cfg.TLSProfile {
	case "", config.TLSProfileChrome:
		tierBIdent = chromeIdentity(o.goos)
		tierBS = newOriginPool(func() (sender, error) {
			return newTLSSender(profiles.Chrome_154, pinnedDialer)
		})
		if o.goos == "darwin" {
			macOSFirefox = &tierBRoute{
				sender: newOriginPool(func() (sender, error) {
					return newTLSSender(profiles.Firefox_148, pinnedDialer)
				}),
				identity: firefoxIdentity(o.goos),
			}
		}
	case config.TLSProfileFirefox:
		tierBIdent = firefoxIdentity(o.goos)
		tierBS = newOriginPool(func() (sender, error) {
			return newTLSSender(profiles.Firefox_148, pinnedDialer)
		})
	case config.TLSProfileStd:
		tierBS = stdS
	default:
		return nil, serr.New(serr.CodeInvalidRequest, "unsupported tls profile: "+string(cfg.TLSProfile))
	}

	maxBytes := int64(cfg.MaxBodyMB) * 1024 * 1024
	if maxBytes <= 0 {
		maxBytes = defaultMaxBodyBytes
	}

	c := &Client{
		cfg:               cfg,
		version:           o.version,
		defaultMaxBytes:   maxBytes,
		stdSender:         stdS,
		publicStdSender:   publicStdS,
		tierBSender:       tierBS,
		tierBIdentity:     tierBIdent,
		tierBMacOSFirefox: macOSFirefox,
	}

	searxURLs := cfg.Credentials.EffectiveSearXNGURLs()
	if len(searxURLs) > 0 {
		c.pinnedSenders = make(map[string]sender, len(searxURLs))
		c.pinnedHostErrs = make(map[string]error)
		for _, rawSearXNG := range searxURLs {
			u, err := validateHTTPURL(rawSearXNG)
			if err != nil {
				if c.pinnedHostErr == nil {
					c.pinnedHostErr = err
				}
				continue
			}
			hostKey := pinnedHostKey(u.Hostname())
			if _, exists := c.pinnedSenders[hostKey]; exists {
				continue
			}
			hpDialer, err := netutil.NewHostPinnedDialer(ctx, u.Hostname(), cachedResolver, egressCtrl)
			if err != nil {
				c.pinnedHostErrs[hostKey] = err
				if c.pinnedHostErr == nil {
					c.pinnedHostErr = err
				}
				continue
			}
			ps := newStdSender(hpDialer)
			c.pinnedSenderList = append(c.pinnedSenderList, ps)
			c.pinnedSenders[hostKey] = ps
			canonKey := pinnedHostKey(hpDialer.Host())
			if canonKey != "" && canonKey != hostKey {
				c.pinnedSenders[canonKey] = ps
			}
		}
	} else {
		c.pinnedHostErr = serr.New(serr.CodeForbiddenHost, "pinned host is not configured")
	}

	return c, nil
}

// Close releases idle connections held by underlying transports.
func (c *Client) Close() {
	if c.stdSender != nil {
		c.stdSender.Close()
	}
	if c.publicStdSender != nil && c.publicStdSender != c.stdSender {
		c.publicStdSender.Close()
	}
	if c.tierBSender != nil && c.tierBSender != c.stdSender {
		c.tierBSender.Close()
	}
	if c.tierBMacOSFirefox != nil {
		c.tierBMacOSFirefox.sender.Close()
	}
	for _, ps := range c.pinnedSenderList {
		if ps != nil {
			ps.Close()
		}
	}
}

// Do executes req according to its Tier, AllowedHosts, redirect policy, and MaxBodyBytes.
func (c *Client) Do(ctx context.Context, req engine.HTTPRequest) (engine.HTTPResponse, error) {
	start := time.Now()
	target, err := validateHTTPURL(req.URL)
	if err != nil {
		return engine.HTTPResponse{}, err
	}
	if !netutil.HostAllowed(target.Hostname(), req.AllowedHosts) {
		return engine.HTTPResponse{}, serr.New(serr.CodeForbiddenHost, "host "+target.Hostname()+" is not in engine allowlist")
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	maxBytes := req.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = c.defaultMaxBytes
	}

	forcePublic := isForcePublicOnly(ctx)
	if forcePublic && req.PinnedHost {
		return engine.HTTPResponse{}, serr.New(serr.CodeSSRFBlocked, "pinned host is forbidden for public-only requests")
	}

	noRedirects := req.NoRedirects || req.Tier == engine.TierC || hasCredentialHeaders(req.Headers)

	s, headers, err := c.selectTransport(req, forcePublic)
	if err != nil {
		return engine.HTTPResponse{}, err
	}

	bodyBytes := req.Body
	current := target

	for hop := 0; ; hop++ {
		httpReq, err := http.NewRequestWithContext(ctx, method, current.String(), cloneBodyReader(bodyBytes))
		if err != nil {
			return engine.HTTPResponse{}, serr.Wrap(serr.CodeInvalidURL, "build request", err)
		}
		httpReq.Header = headers.Clone()

		resp, err := s.Do(httpReq)
		if err != nil {
			return engine.HTTPResponse{}, classifyError(ctx, err)
		}

		if isRedirectStatus(resp.StatusCode) {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_ = resp.Body.Close()

			if noRedirects {
				return engine.HTTPResponse{}, serr.New(serr.CodeForbiddenHost, "redirects are refused for this request")
			}
			if hop >= defaultMaxRedirects {
				return engine.HTTPResponse{}, serr.New(serr.CodeFetchFailed, "too many redirects")
			}
			if loc == "" {
				return engine.HTTPResponse{}, serr.New(serr.CodeFetchFailed, "redirect missing Location header")
			}
			rel, err := url.Parse(loc)
			if err != nil {
				return engine.HTTPResponse{}, serr.Wrap(serr.CodeInvalidURL, "parse redirect Location", err)
			}
			next, err := validateHTTPURL(current.ResolveReference(rel).String())
			if err != nil {
				return engine.HTTPResponse{}, err
			}
			if !netutil.HostAllowed(next.Hostname(), req.AllowedHosts) {
				return engine.HTTPResponse{}, serr.New(serr.CodeForbiddenHost, "redirect host "+next.Hostname()+" is not in engine allowlist")
			}
			if strings.EqualFold(current.Scheme, "https") && strings.EqualFold(next.Scheme, "http") && hasSensitiveHeaders(headers) {
				return engine.HTTPResponse{}, serr.New(serr.CodeForbiddenHost, "refusing HTTPS to HTTP downgrade redirect with sensitive headers")
			}
			if !strings.EqualFold(current.Hostname(), next.Hostname()) || !strings.EqualFold(current.Scheme, next.Scheme) {
				stripSensitiveHeaders(headers)
			}
			if resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther {
				if method != http.MethodGet && method != http.MethodHead {
					method = http.MethodGet
					bodyBytes = nil
					headers.Del("Content-Length")
					headers.Del("Content-Type")
				}
			}
			current = next
			continue
		}

		data, readErr := readResponseBody(resp, maxBytes)
		respHeaders := resp.Header.Clone()
		statusCode := resp.StatusCode
		_ = resp.Body.Close()
		if readErr != nil {
			return engine.HTTPResponse{}, classifyError(ctx, readErr)
		}

		return engine.HTTPResponse{
			StatusCode: statusCode,
			Headers:    respHeaders,
			Body:       data,
			FinalURL:   current.String(),
			Duration:   time.Since(start),
		}, nil
	}
}

func (c *Client) selectTransport(req engine.HTTPRequest, forcePublic bool) (sender, http.Header, error) {
	switch req.Tier {
	case "", engine.TierA:
		if forcePublic && c.publicStdSender != nil {
			return c.publicStdSender, c.tierAHeaders(req.Headers), nil
		}
		return c.stdSender, c.tierAHeaders(req.Headers), nil
	case engine.TierB:
		if forcePublic && c.cfg.AllowPrivate && c.publicStdSender != nil {
			return c.publicStdSender, c.tierBHeaders(c.tierBIdentity, req.Headers), nil
		}
		if c.tierBMacOSFirefox != nil && slices.Contains(macOSFirefoxHosts, requestHost(req.URL)) {
			return c.tierBMacOSFirefox.sender, c.tierBHeaders(c.tierBMacOSFirefox.identity, req.Headers), nil
		}
		return c.tierBSender, c.tierBHeaders(c.tierBIdentity, req.Headers), nil
	case engine.TierC:
		s := c.stdSender
		if forcePublic && c.publicStdSender != nil {
			s = c.publicStdSender
		}
		if req.PinnedHost {
			hostKey := pinnedHostKey(requestHost(req.URL))
			if ps, ok := c.pinnedSenders[hostKey]; ok {
				s = ps
			} else if perr, ok := c.pinnedHostErrs[hostKey]; ok {
				return nil, nil, perr
			} else if len(c.pinnedSenders) == 0 && c.pinnedHostErr != nil {
				return nil, nil, c.pinnedHostErr
			} else {
				return nil, nil, serr.New(serr.CodeSSRFBlocked, "host "+hostKey+" is not a configured pinned host")
			}
		}
		return s, c.tierAHeaders(req.Headers), nil
	default:
		return nil, nil, serr.New(serr.CodeInvalidRequest, "unsupported tier "+string(req.Tier))
	}
}

func (c *Client) tierAHeaders(caller http.Header) http.Header {
	h := http.Header{
		"User-Agent":      {brand.PoliteUserAgent(c.version, c.cfg.ContactEmail)},
		"Accept-Encoding": {"gzip, deflate, br, zstd"},
	}
	mergeCallerHeaders(h, caller)
	return h
}

// requestHost returns the lower-case host name of a request URL, or "" when it does not parse.
func requestHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func pinnedHostKey(host string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
}

func (c *Client) tierBHeaders(identity, caller http.Header) http.Header {
	h := http.Header{
		"Accept":          {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		"Accept-Language": {"en-US,en;q=0.9"},
		"Accept-Encoding": {"gzip, deflate, br, zstd"},
	}
	if identity != nil {
		for k, vals := range identity {
			h[k] = append([]string(nil), vals...)
		}
	} else {
		h.Set("User-Agent", brand.PoliteUserAgent(c.version, c.cfg.ContactEmail))
	}
	mergeCallerHeaders(h, caller)
	return h
}

func mergeCallerHeaders(dst, caller http.Header) {
	for k, vals := range caller {
		canonical := http.CanonicalHeaderKey(k)
		if canonical == "Accept-Encoding" || len(vals) == 0 {
			continue
		}
		dst[canonical] = append([]string(nil), vals...)
	}
}

func readResponseBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	encoding := strings.Join(headerValuesFold(resp.Header, "Content-Encoding"), ",")
	if strings.TrimSpace(encoding) == "" && resp.ContentLength > maxBytes {
		return nil, serr.New(serr.CodeBodyTooLarge, "response Content-Length exceeds limit")
	}
	return readBoundedBody(resp.Body, encoding, maxBytes)
}

func headerValuesFold(h http.Header, target string) []string {
	var out []string
	for k, vals := range h {
		if strings.EqualFold(k, target) {
			out = append(out, vals...)
		}
	}
	return out
}

func newStdSender(dialer netutil.ContextDialer) sender {
	transport := &http.Transport{
		DialContext:         dialer.DialContext,
		ForceAttemptHTTP2:   true,
		DisableCompression:  true,
		Proxy:               nil,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     idleConnTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(128),
		},
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return stdSender{client: client, transport: transport}
}

func newTLSSender(profile profiles.ClientProfile, dialer netutil.ContextDialer) (sender, error) {
	idle := idleConnTimeout
	client, err := tlsclient.NewHttpClient(
		tlsclient.NewNoopLogger(),
		tlsclient.WithClientProfile(profile),
		tlsclient.WithDialContext(dialer.DialContext),
		tlsclient.WithNotFollowRedirects(),
		tlsclient.WithDisableHttp3(),
		tlsclient.WithTimeoutMilliseconds(0),
		tlsclient.WithTransportOptions(&tlsclient.TransportOptions{
			IdleConnTimeout:    &idle,
			DisableCompression: true,
		}),
	)
	if err != nil {
		return nil, err
	}
	return tlsSender{client: client}, nil
}

type stdSender struct {
	client    *http.Client
	transport *http.Transport
}

func (s stdSender) Do(req *http.Request) (*http.Response, error) {
	return s.client.Do(req)
}

func (s stdSender) Close() {
	s.transport.CloseIdleConnections()
}

type tlsSender struct {
	client tlsclient.HttpClient
}

func (s tlsSender) Do(req *http.Request) (*http.Response, error) {
	var body io.Reader
	if req.Body != nil {
		body = req.Body
	}
	fReq, err := fhttp.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), body)
	if err != nil {
		return nil, err
	}
	fReq.Header = fhttp.Header(req.Header)
	fReq.ContentLength = req.ContentLength

	resp, err := s.client.Do(fReq)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status:        resp.Status,
		StatusCode:    resp.StatusCode,
		Header:        http.Header(resp.Header),
		Body:          resp.Body,
		ContentLength: resp.ContentLength,
	}, nil
}

func (s tlsSender) Close() {
	s.client.Close()
}

// browserPlatform is how a browser on one operating system names itself. Chrome and Firefox report a frozen platform
// string that does not change with the CPU, so the table has one row per operating system.
type browserPlatform struct {
	chromeOS  string // the platform part of the Chrome user agent
	firefoxOS string // the platform part of the Firefox user agent
	hintName  string // the Sec-Ch-Ua-Platform value, without quotes
}

func platformFor(goos string) browserPlatform {
	switch goos {
	case "darwin":
		return browserPlatform{chromeOS: "Macintosh; Intel Mac OS X 10_15_7", firefoxOS: "Macintosh; Intel Mac OS X 10.15", hintName: "macOS"}
	case "windows":
		return browserPlatform{chromeOS: "Windows NT 10.0; Win64; x64", firefoxOS: "Windows NT 10.0; Win64; x64", hintName: "Windows"}
	default:
		return browserPlatform{chromeOS: "X11; Linux x86_64", firefoxOS: "X11; Linux x86_64", hintName: "Linux"}
	}
}

// chromeIdentity returns the headers of the Chrome TLS profile, with the platform of the operating system goos.
func chromeIdentity(goos string) http.Header {
	p := platformFor(goos)
	return http.Header{
		"User-Agent":         {"Mozilla/5.0 (" + p.chromeOS + ") AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"},
		"Sec-Ch-Ua":          {`"Chromium";v="154", "Google Chrome";v="154", "Not:A-Brand";v="99"`},
		"Sec-Ch-Ua-Mobile":   {"?0"},
		"Sec-Ch-Ua-Platform": {`"` + p.hintName + `"`},
	}
}

// firefoxIdentity returns the headers of the Firefox TLS profile, with the platform of the operating system goos. Firefox
// sends no client hints.
func firefoxIdentity(goos string) http.Header {
	p := platformFor(goos)
	return http.Header{
		"User-Agent": {"Mozilla/5.0 (" + p.firefoxOS + "; rv:148.0) Gecko/20100101 Firefox/148.0"},
	}
}

func validateHTTPURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, serr.New(serr.CodeInvalidURL, "URL is empty")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, serr.Wrap(serr.CodeInvalidURL, "parse URL", err)
	}
	if u.User != nil {
		return nil, serr.New(serr.CodeInvalidURL, "URL userinfo is not allowed")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, serr.New(serr.CodeInvalidURL, "URL scheme must be http or https")
	}
	if u.Hostname() == "" {
		return nil, serr.New(serr.CodeInvalidURL, "URL host is required")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, serr.New(serr.CodeInvalidURL, "URL port must be 1 to 65535")
		}
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func hasCredentialHeaders(h http.Header) bool {
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		switch strings.ToLower(k) {
		case "authorization", "api-key", "x-api-key", "x-subscription-token":
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func hasSensitiveHeaders(h http.Header) bool {
	if hasCredentialHeaders(h) {
		return true
	}
	for k, vals := range h {
		if strings.EqualFold(k, "Cookie") && len(vals) > 0 {
			return true
		}
	}
	return false
}

func stripSensitiveHeaders(h http.Header) {
	for k := range h {
		switch strings.ToLower(k) {
		case "authorization", "cookie", "x-api-key", "x-subscription-token", "api-key":
			delete(h, k)
		}
	}
}

// SanitizeError strips URL query/fragment/userinfo and secret query parameters from transport errors.
func SanitizeError(err error) error {
	return serr.SanitizeError(err)
}

// SanitizeErrorMessage strips URL query/fragment/userinfo and secret query parameters from error text.
func SanitizeErrorMessage(msg string) string {
	return serr.SanitizeErrorMessage(msg)
}

func classifyError(ctx context.Context, err error) error {
	err = serr.SanitizeError(err)
	var se *serr.Error
	if errors.As(err, &se) {
		return err
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return serr.Wrap(serr.CodeUpstreamTimeout, "upstream request timed out", err)
	}
	return serr.Wrap(serr.CodeFetchFailed, "HTTP request failed", err)
}
