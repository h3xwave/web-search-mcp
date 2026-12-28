//go:build windows

package netutil

import (
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// systemProxyURL reads the Windows per-user Internet Settings proxy configuration
// (for example, Clash Verge Rev's system proxy at 127.0.0.1:7897).
func systemProxyURL(req *http.Request) (*url.URL, error) {
	k, err := registry.OpenKey(
		registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`,
		registry.QUERY_VALUE,
	)
	if err != nil {
		return nil, nil
	}
	defer k.Close()

	enabled, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enabled == 0 {
		return nil, nil
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil || strings.TrimSpace(server) == "" {
		return nil, nil
	}
	override, _, _ := k.GetStringValue("ProxyOverride")

	if req != nil && req.URL != nil && matchesWindowsProxyOverride(req.URL.Hostname(), override) {
		return nil, nil
	}

	raw := pickProxyForScheme(server, req)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil
	}
	return u, nil
}

func pickProxyForScheme(server string, req *http.Request) string {
	s := strings.TrimSpace(server)
	if !strings.Contains(s, "=") {
		return s
	}
	scheme := "http"
	if req != nil && req.URL != nil && req.URL.Scheme != "" {
		scheme = strings.ToLower(req.URL.Scheme)
	}
	var fallback string
	for _, part := range strings.Split(s, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		if k == scheme {
			return v
		}
		if fallback == "" && (k == "http" || k == "https") {
			fallback = v
		}
	}
	return fallback
}

func matchesWindowsProxyOverride(host, override string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if strings.TrimSpace(override) == "" {
		return false
	}
	for _, raw := range strings.Split(override, ";") {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if pat == "<local>" && !strings.Contains(h, ".") {
			return true
		}
		if pat == h {
			return true
		}
		if strings.HasPrefix(pat, "*.") && strings.HasSuffix(h, pat[1:]) {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(h, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}
