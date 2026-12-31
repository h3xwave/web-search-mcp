package netutil

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestIsPublicAddr(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"::1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.10", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"198.18.0.1", false},
		{"0.0.0.0", false},
		{"::ffff:10.0.0.5", false},
		{"fe80::1", false},
		{"fc00::1", false},
	}
	for _, tc := range cases {
		addr := netip.MustParseAddr(tc.ip)
		if got := IsPublicAddr(addr); got != tc.want {
			t.Errorf("IsPublicAddr(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestIsPublicAddrRejectsSpecialRanges(t *testing.T) {
	for _, addr := range []netip.Addr{
		netip.AddrFrom4([4]byte{192, 0, 0, 1}),
		netip.AddrFrom4([4]byte{192, 0, 2, 1}),
		netip.AddrFrom4([4]byte{198, 51, 100, 1}),
		netip.AddrFrom4([4]byte{203, 0, 113, 1}),
		netip.MustParseAddr("64:ff9b::1"),
		netip.MustParseAddr("2002::1"),
		netip.MustParseAddr("2001:db8::1"),
	} {
		if IsPublicAddr(addr) {
			t.Errorf("IsPublicAddr(%s) = true, want false", addr)
		}
	}
}

func TestProxyFuncRejectsMalformedExplicitURL(t *testing.T) {
	proxy := ProxyFunc("http://%gh&")
	if _, err := proxy(nil); err == nil {
		t.Fatal("malformed explicit proxy should return an error")
	}
}

func TestValidateTargetURLBlocksSSRF(t *testing.T) {
	blocked := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/a",
		"http://localhost:3425/mcp",
		"http://127.0.0.1:8080/",
		"http://[::1]:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.0.1/",
		"http://10.0.0.5/secret",
		"http://service.internal/api",
		"http://printer.local/",
	}
	for _, raw := range blocked {
		if _, _, err := ValidateTargetURL(context.Background(), raw, false, false); err == nil {
			t.Errorf("expected ValidateTargetURL(%q) to fail", raw)
		}
	}

	// Valid public URL passes without DNS lookup.
	if _, _, err := ValidateTargetURL(context.Background(), "https://example.com/docs", false, false); err != nil {
		t.Errorf("expected public URL to pass, got %v", err)
	}

	// Explicit opt-in allows private URL.
	if _, _, err := ValidateTargetURL(context.Background(), "http://127.0.0.1:8080/", true, false); err != nil {
		t.Errorf("expected allowPrivate=true to permit loopback, got %v", err)
	}
}

func TestSafeClientRedirectGuardRevalidatesTarget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "http://127.0.0.1:8080/private", http.StatusFound)
		case "/public":
			http.Redirect(w, r, "http://1.1.1.1/final", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer server.Close()
	_, serverPort, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if port != serverPort {
			port = serverPort
		}
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	client := newSafeFetchClient("direct", time.Second, false, dial)
	if _, err := client.Get("http://1.1.1.1/start"); err == nil {
		t.Fatalf("expected redirect to loopback to be blocked")
	}
	resp, err := client.Get("http://1.1.1.1/public")
	if err != nil {
		t.Fatalf("expected public redirect through injected dialer: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected public redirect status: %d", resp.StatusCode)
	}
}

func TestSafeClientProxyModeBlocksPrivateDomainAndFakeIP(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer proxyServer.Close()

	lookup := func(_ context.Context, _ string, host string) ([]netip.Addr, error) {
		switch host {
		case "intranet.corp":
			return []netip.Addr{netip.MustParseAddr("10.0.0.8")}, nil
		case "meta.corp":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "fakeip.example.com":
			return []netip.Addr{netip.MustParseAddr("198.18.0.42")}, nil
		default:
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
	}

	client := newSafeFetchClientWithLookup(proxyServer.URL, 2*time.Second, false, nil, lookup)

	// Private-resolving domains must be blocked even when going through a proxy.
	for _, target := range []string{"http://intranet.corp/secret", "http://meta.corp/latest", "http://198.18.0.42/literal"} {
		if resp, err := client.Get(target); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected %s to be blocked under proxy mode", target)
		}
	}

	// Clash Fake-IP domain (198.18.0.0/15) is blocked by default because the proxy may resolve it differently.
	if resp, err := client.Get("http://fakeip.example.com/page"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected Fake-IP domain to be blocked by default")
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"auto", "auto"},
		{"direct", "direct"},
		{"http://alice:supersecret@proxy.example.com:7897", "http://proxy.example.com:7897"},
		{"https://api.example.com/v1/systemone?api_key=sk-12345#frag", "https://api.example.com/v1/systemone"},
		{"user:pass@127.0.0.1:7897", "127.0.0.1:7897"},
	}
	for _, tc := range cases {
		if got := RedactURL(tc.in); got != tc.want {
			t.Errorf("RedactURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
