package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

var specialPrefixes = []netip.Prefix{
	netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 0, 0}), 24),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, 0}), 24),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 88, 99, 0}), 24),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 51, 100, 0}), 24),
	netip.PrefixFrom(netip.AddrFrom4([4]byte{203, 0, 113, 0}), 24),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// ProxyFunc builds an http.Transport Proxy function honoring:
//   - "direct": never proxy
//   - "auto" / "": HTTP(S)_PROXY env -> OS system proxy (Windows Internet Settings) -> direct
//   - explicit URL: fixed proxy (bypassing localhost/loopback)
func ProxyFunc(mode string) func(*http.Request) (*url.URL, error) {
	m := strings.TrimSpace(mode)
	switch strings.ToLower(m) {
	case "direct", "none", "off":
		return nil
	case "", "auto", "system":
		return func(req *http.Request) (*url.URL, error) {
			if u, err := http.ProxyFromEnvironment(req); err != nil || u != nil {
				return u, err
			}
			return systemProxyURL(req)
		}
	default:
		raw := m
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			return func(*http.Request) (*url.URL, error) {
				return nil, fmt.Errorf("invalid proxy URL: %w", err)
			}
		}
		return func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil {
				h := strings.ToLower(req.URL.Hostname())
				if h == "localhost" || h == "127.0.0.1" || h == "::1" {
					return nil, nil
				}
			}
			return parsed, nil
		}
	}
}

// RedactURL strips credentials (userinfo), query parameters, and fragments from a URL
// before writing it to logs or status responses. Non-URL keywords (e.g. "auto", "direct")
// are returned unchanged.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	switch strings.ToLower(trimmed) {
	case "auto", "direct", "none", "off", "system":
		return trimmed
	}
	parseTarget := trimmed
	hadScheme := strings.Contains(trimmed, "://")
	if !hadScheme {
		parseTarget = "http://" + trimmed
	}
	u, err := url.Parse(parseTarget)
	if err != nil || u.Host == "" {
		if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		if at := strings.LastIndex(trimmed, "@"); at >= 0 {
			trimmed = trimmed[at+1:]
		}
		return trimmed
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	if !hadScheme {
		return strings.TrimPrefix(u.String(), "http://")
	}
	return u.String()
}

// IsPublicAddr reports whether addr is a globally routable public IP address.
func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() {
		if cgnatPrefix.Contains(addr) || benchPrefix.Contains(addr) {
			return false
		}
		b := addr.As4()
		if b[0] == 0 || b[0] >= 240 { // 0.0.0.0/8, reserved/broadcast
			return false
		}
	}
	for _, prefix := range specialPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// validateTargetURLWithLookup validates the URL and, when requested, all resolved addresses
// against the public-address policy before a request is allowed to proceed.
func validateTargetURLWithLookup(
	ctx context.Context,
	rawURL string,
	allowPrivate bool,
	resolveDNS bool,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
) (*url.URL, []netip.Addr, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, nil, errors.New("url is required")
	}
	if len(trimmed) > 8192 {
		return nil, nil, errors.New("url exceeds maximum length (8192)")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, nil, fmt.Errorf("unsupported url scheme %q (only http and https are allowed)", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, nil, errors.New("url missing host")
	}

	if allowPrivate {
		return u, nil, nil
	}

	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "localhost" ||
		strings.HasSuffix(lowerHost, ".localhost") ||
		strings.HasSuffix(lowerHost, ".local") ||
		strings.HasSuffix(lowerHost, ".internal") ||
		lowerHost == "metadata.google.internal" {
		return nil, nil, fmt.Errorf("blocked private/local host %q", host)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if !IsPublicAddr(addr) {
			return nil, nil, fmt.Errorf("blocked non-public IP address %q", host)
		}
		return u, []netip.Addr{addr.Unmap()}, nil
	}

	if !resolveDNS {
		return u, nil, nil
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}

	addrs, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	allowedAddrs := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		unmapped := a.Unmap()
		if !IsPublicAddr(unmapped) {
			return nil, nil, fmt.Errorf("blocked host %q resolving to non-public IP %s", host, unmapped)
		}
		allowedAddrs = append(allowedAddrs, unmapped)
	}
	return u, allowedAddrs, nil
}

// ValidateTargetURL checks that rawURL is a valid http(s) URL and, unless allowPrivate
// is true, refuses loopback, private/LAN, link-local, metadata, and internal hostnames.
// When resolveDNS is true and host is a domain name, all resolved A/AAAA records must be public.
func ValidateTargetURL(ctx context.Context, rawURL string, allowPrivate bool, resolveDNS bool) (*url.URL, []netip.Addr, error) {
	return validateTargetURLWithLookup(ctx, rawURL, allowPrivate, resolveDNS, nil)
}

// NewAPIClient creates an HTTP client configured for upstream search/extract APIs.
func NewAPIClient(proxyMode string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                 ProxyFunc(proxyMode),
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

type safeFetchRoundTripper struct {
	base         http.RoundTripper
	allowPrivate bool
	lookup       func(context.Context, string, string) ([]netip.Addr, error)
}

func (rt *safeFetchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !rt.allowPrivate {
		// Always validate the target URL and resolve domain names via DNS before dialing,
		// including when routing through a proxy (where DialContext sees only the proxy address).
		// A proxy may resolve the hostname differently from the local resolver. Do not
		// treat Clash Fake-IP ranges as trusted; private-address access must be explicit.
		if _, _, err := validateTargetURLWithLookup(req.Context(), req.URL.String(), false, true, rt.lookup); err != nil {
			return nil, err
		}
	}
	return rt.base.RoundTrip(req)
}

// NewSafeFetchClient creates an SSRF-guarded HTTP client for local HTML fallback fetching.
// When dialing directly (no proxy), DNS resolution and public-IP pinning happen inside DialContext;
// when routing through a proxy, target domains are still resolved and checked for private/LAN IPs.
func NewSafeFetchClient(proxyMode string, timeout time.Duration, allowPrivate bool) *http.Client {
	return newSafeFetchClientWithLookup(proxyMode, timeout, allowPrivate, nil, nil)
}

func newSafeFetchClient(proxyMode string, timeout time.Duration, allowPrivate bool, dialOverride func(context.Context, string, string) (net.Conn, error)) *http.Client {
	return newSafeFetchClientWithLookup(proxyMode, timeout, allowPrivate, dialOverride, nil)
}

func newSafeFetchClientWithLookup(
	proxyMode string,
	timeout time.Duration,
	allowPrivate bool,
	dialOverride func(context.Context, string, string) (net.Conn, error),
	lookup func(context.Context, string, string) ([]netip.Addr, error),
) *http.Client {
	proxyFn := ProxyFunc(proxyMode)
	baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}

	tr := &http.Transport{
		Proxy:                 proxyFn,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if !allowPrivate {
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if dialOverride != nil {
				return dialOverride(ctx, network, address)
			}
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			// If a proxy is active for HTTPS CONNECT / HTTP proxy, DialContext is called
			// with the proxy's own host:port (often 127.0.0.1:7897), so allow dialing the proxy
			// while safeFetchRoundTripper + CheckRedirect resolve and guard target URLs.
			if isConfiguredProxyHost(proxyFn, address) {
				return baseDialer.DialContext(ctx, network, address)
			}
			if addr, err := netip.ParseAddr(host); err == nil {
				if !IsPublicAddr(addr) {
					return nil, fmt.Errorf("blocked dial to non-public IP %s", addr)
				}
				return baseDialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			}
			addrs, err := lookup(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no IP addresses for host %q", host)
			}
			var lastErr error
			for _, a := range addrs {
				unmapped := a.Unmap()
				if !IsPublicAddr(unmapped) {
					return nil, fmt.Errorf("blocked dial to host %q resolving to non-public IP %s", host, unmapped)
				}
				conn, err := baseDialer.DialContext(ctx, network, net.JoinHostPort(unmapped.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("failed to dial %q", address)
		}
	}

	return &http.Client{
		Transport: &safeFetchRoundTripper{
			base:         tr,
			allowPrivate: allowPrivate,
			lookup:       lookup,
		},
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			_, _, err := validateTargetURLWithLookup(req.Context(), req.URL.String(), allowPrivate, true, lookup)
			return err
		},
	}
}

func isConfiguredProxyHost(proxyFn func(*http.Request) (*url.URL, error), dialAddr string) bool {
	if proxyFn == nil {
		return false
	}
	probeReq, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err != nil {
		return false
	}
	pu, err := proxyFn(probeReq)
	if err != nil || pu == nil {
		return false
	}
	pHost := pu.Host
	if !strings.Contains(pHost, ":") {
		if strings.EqualFold(pu.Scheme, "https") {
			pHost += ":443"
		} else {
			pHost += ":80"
		}
	}
	return strings.EqualFold(pHost, dialAddr)
}
