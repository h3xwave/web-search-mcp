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
			return http.ProxyFromEnvironment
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
	return true
}

// ValidateTargetURL checks that rawURL is a valid http(s) URL and, unless allowPrivate
// is true, refuses loopback, private/LAN, link-local, metadata, and internal hostnames.
// When resolveDNS is true and host is a domain name, all resolved A/AAAA records must be public.
func ValidateTargetURL(ctx context.Context, rawURL string, allowPrivate bool, resolveDNS bool) (*url.URL, []netip.Addr, error) {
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

	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	publicAddrs := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		unmapped := a.Unmap()
		if !IsPublicAddr(unmapped) {
			return nil, nil, fmt.Errorf("blocked host %q resolving to non-public IP %s", host, unmapped)
		}
		publicAddrs = append(publicAddrs, unmapped)
	}
	return u, publicAddrs, nil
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

// NewSafeFetchClient creates an SSRF-guarded HTTP client for local HTML fallback fetching.
// When dialing directly (no proxy), DNS resolution and public-IP pinning happen inside DialContext.
func NewSafeFetchClient(proxyMode string, timeout time.Duration, allowPrivate bool) *http.Client {
	return newSafeFetchClient(proxyMode, timeout, allowPrivate, nil)
}

func newSafeFetchClient(proxyMode string, timeout time.Duration, allowPrivate bool, dialOverride func(context.Context, string, string) (net.Conn, error)) *http.Client {
	proxyFn := ProxyFunc(proxyMode)
	baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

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
			// while CheckRedirect + pre-request ValidateTargetURL guard target URLs.
			if isConfiguredProxyHost(proxyFn, address) {
				return baseDialer.DialContext(ctx, network, address)
			}
			if addr, err := netip.ParseAddr(host); err == nil {
				if !IsPublicAddr(addr) {
					return nil, fmt.Errorf("blocked dial to non-public IP %s", addr)
				}
				return baseDialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			}
			addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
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
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			// When going through a proxy, avoid rejecting Clash Fake-IP via local DNS;
			// still block private IP literals and localhost/.local/.internal hostnames.
			viaProxy := false
			if proxyFn != nil {
				if pu, err := proxyFn(req); err == nil && pu != nil {
					viaProxy = true
				}
			}
			_, _, err := ValidateTargetURL(req.Context(), req.URL.String(), allowPrivate, !viaProxy)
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
