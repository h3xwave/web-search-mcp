package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	blackBoxBuildTimeout   = 2 * time.Minute
	blackBoxProcessTimeout = 45 * time.Second
	blackBoxHTTPTimeout    = 5 * time.Second
)

func TestBlackBoxHTTPServerWithMockProvider(t *testing.T) {
	mockProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/search" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer smoke-key" {
			http.Error(w, "missing smoke key", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query": "black-box",
			"mode":  "pro",
			"results": []map[string]any{
				{
					"title":   "Smoke result",
					"url":     "https://example.com/smoke",
					"snippet": "served by the deterministic mock provider",
				},
			},
		})
	}))
	defer mockProvider.Close()

	addr := freeTCPAddress(t)
	configPath := writeBlackBoxConfig(t, addr, mockProvider.URL)

	binaryName := "web-search-mcp-smoke"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(t.TempDir(), binaryName)
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), blackBoxBuildTimeout)
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binaryPath, ".")
	buildOutput, err := build.CombinedOutput()
	buildTimedOut := buildCtx.Err() == context.DeadlineExceeded
	cancelBuild()
	if err != nil {
		if buildTimedOut {
			t.Fatalf("build server timed out after %s: %v\n%s", blackBoxBuildTimeout, err, buildOutput)
		}
		t.Fatalf("build server: %v\n%s", err, buildOutput)
	}

	var stdout, stderr bytes.Buffer
	processCtx, cancelProcess := context.WithTimeout(context.Background(), blackBoxProcessTimeout)
	cmd := exec.CommandContext(processCtx, binaryPath, "--config", configPath)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancelProcess()
		t.Fatalf("start server: %v", err)
	}
	processDone := make(chan error, 1)
	go func() {
		processDone <- cmd.Wait()
	}()
	t.Cleanup(func() {
		cancelProcess()
		select {
		case <-processDone:
		case <-time.After(5 * time.Second):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-processDone:
			case <-time.After(time.Second):
			}
		}
	})

	baseURL := "http://" + addr
	waitForHealth(t, baseURL+"/healthz")

	unauthorizedStatus, _ := callMCPStatus(t, baseURL+"/mcp", "wrong-token", map[string]any{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if unauthorizedStatus != http.StatusUnauthorized {
		t.Fatalf("expected invalid Bearer token to return %d, got %d", http.StatusUnauthorized, unauthorizedStatus)
	}

	listBody := callMCP(t, baseURL+"/mcp", "smoke-token", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if listBody["error"] != nil {
		t.Fatalf("tools/list returned an error: %v", listBody["error"])
	}

	searchBody := callMCP(t, baseURL+"/mcp", "smoke-token", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "web_search",
			"arguments": map[string]any{
				"query": "black-box",
			},
		},
	})
	if searchBody["error"] != nil {
		t.Fatalf("tools/call returned an error: %v", searchBody["error"])
	}
	rawResult, ok := searchBody["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing MCP result: %v", searchBody)
	}
	rawContent, ok := rawResult["content"].([]any)
	if !ok || len(rawContent) == 0 {
		t.Fatalf("missing MCP content: %v", rawResult)
	}
	contentItem, ok := rawContent[0].(map[string]any)
	if !ok || !strings.Contains(fmt.Sprint(contentItem["text"]), "Smoke result") {
		t.Fatalf("unexpected search content: %v", rawResult)
	}
}

func freeTCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve TCP address: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release TCP address: %v", err)
	}
	return addr
}

func writeBlackBoxConfig(t *testing.T, addr, providerURL string) string {
	t.Helper()
	config := fmt.Sprintf(`server:
  transport: http
  addr: %s
  path: /mcp
  bearer_token: smoke-token
  request_timeout: 10s
  provider_timeout: 2s
  state_file: off
network:
  proxy: direct
routing:
  search_order: [keenable]
  fetch_order: [keenable]
  policy: ordered
  search_strategy: single
providers:
  quota_refresh_interval: 1h
  keenable:
    enabled: true
    api_keys: [smoke-key]
    key_strategy: ordered
    base_url: %s
    app_title: web-search-mcp
    search_mode: pro
  tavily:
    enabled: false
`, addr, providerURL)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatalf("write smoke config: %v", err)
	}
	return path
}

func waitForHealth(t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server did not become healthy at %s", url)
}

func callMCP(t *testing.T, url, token string, request map[string]any) map[string]any {
	t.Helper()
	status, body := callMCPStatus(t, url, token, request)
	if status != http.StatusOK {
		t.Fatalf("MCP status %d: %s", status, body)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode MCP response: %v; body=%s", err, body)
	}
	return decoded
}

func callMCPStatus(t *testing.T, url, token string, request map[string]any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal MCP request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("create MCP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	client := &http.Client{Timeout: blackBoxHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("call MCP: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		t.Fatalf("read MCP response: %v", err)
	}
	return resp.StatusCode, body
}

func TestBlackBoxHTTPNonLoopbackRefusesEmptyBearerToken(t *testing.T) {
	binaryName := "web-search-mcp-auth-check"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(t.TempDir(), binaryName)
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), blackBoxBuildTimeout)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binaryPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build server: %v\n%s", err, out)
	}

	runCtx, cancelRun := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRun()
	cmd := exec.CommandContext(runCtx, binaryPath, "--transport", "http", "--addr", "0.0.0.0:3430", "--state", "off", "--check")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for 0.0.0.0 HTTP without bearer_token, got output:\n%s", out)
	}
	if !strings.Contains(string(out), "bearer_token is required") {
		t.Fatalf("expected bearer_token error message, got:\n%s", out)
	}
}
