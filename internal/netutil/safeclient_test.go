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
			http.Redirect(w, r, "http://198.51.100.11/final", http.StatusFound)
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
	if _, err := client.Get("http://198.51.100.10/start"); err == nil {
		t.Fatalf("expected redirect to loopback to be blocked")
	}
	resp, err := client.Get("http://198.51.100.10/public")
	if err != nil {
		t.Fatalf("expected public redirect through injected dialer: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected public redirect status: %d", resp.StatusCode)
	}
}
