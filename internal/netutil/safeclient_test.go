package netutil

import (
	"context"
	"net/http"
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
	client := NewSafeFetchClient("direct", time.Second, false)
	initial, err := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/private", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(blocked, []*http.Request{initial}); err == nil {
		t.Fatalf("expected redirect to loopback to be blocked")
	}
	public, err := http.NewRequest(http.MethodGet, "https://example.org/next", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(public, []*http.Request{initial}); err != nil {
		t.Fatalf("expected public redirect to pass: %v", err)
	}
}
