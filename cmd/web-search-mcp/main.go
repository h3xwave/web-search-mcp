package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/mcpserver"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
	"github.com/h3xwave/web-search-mcp/internal/router"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	// Never write logs to stdout: stdout is reserved for MCP stdio JSON-RPC framing.
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags)

	var (
		configPath  = flag.String("config", "", "Path to YAML config file (or set WEB_SEARCH_MCP_CONFIG)")
		transport   = flag.String("transport", "", "Transport mode override: stdio or http")
		addr        = flag.String("addr", "", "HTTP listen address override (e.g. 127.0.0.1:3430)")
		httpPath    = flag.String("path", "", "Streamable HTTP path override (default /mcp)")
		proxyMode   = flag.String("proxy", "", "Proxy mode override: auto, direct, or http://host:port")
		policy      = flag.String("policy", "", "Routing policy override: adaptive, ordered, round_robin, fastest, cheapest")
		strategy    = flag.String("strategy", "", "Search strategy override: single, hedged, fused, auto")
		stateFile   = flag.String("state", "", "State persistence file path override (or 'off')")
		checkOnly   = flag.Bool("check", false, "Validate config and print redacted provider status, then exit")
		syncQuota   = flag.Bool("sync-quota", false, "With --check, live-sync Tavily /usage and Keenable /v1/billing before printing")
		showVersion = flag.Bool("version", false, "Print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("%s %s\n", mcpserver.ServerName, mcpserver.ServerVersion)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if v := strings.ToLower(strings.TrimSpace(*transport)); v != "" {
		cfg.Server.Transport = v
	}
	if v := strings.TrimSpace(*addr); v != "" {
		cfg.Server.Addr = v
	}
	if v := strings.TrimSpace(*httpPath); v != "" {
		if !strings.HasPrefix(v, "/") {
			v = "/" + v
		}
		cfg.Server.Path = v
	}
	if v := strings.TrimSpace(*proxyMode); v != "" {
		cfg.Network.Proxy = v
	}
	if v := strings.ToLower(strings.TrimSpace(*policy)); v != "" {
		cfg.Routing.Policy = v
	}
	if v := strings.ToLower(strings.TrimSpace(*strategy)); v != "" {
		cfg.Routing.SearchStrategy = v
	}
	if v := strings.TrimSpace(*stateFile); v != "" {
		if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
			cfg.Server.StateFile = ""
		} else {
			cfg.Server.StateFile = v
		}
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	r := router.New(cfg)
	if *checkOnly {
		r.SetStateReadOnly()
	}
	defer func() {
		if err := r.Close(); err != nil {
			log.Printf("close router: %v", err)
		}
	}()

	if *checkOnly {
		var syncErrs map[string]string
		if *syncQuota {
			syncCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			syncErrs = r.RefreshQuotas(syncCtx)
			cancel()
		}
		status := r.Status()
		if len(syncErrs) > 0 {
			status.SyncErrors = syncErrs
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(status); err != nil {
			return fmt.Errorf("encode status: %w", err)
		}
		return nil
	}

	srv := mcpserver.New(cfg, r)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Kick off non-blocking startup + periodic live quota sync.
	r.StartBackground(ctx)

	switch cfg.Server.Transport {
	case "stdio":
		if err := srv.RunStdio(ctx); err != nil {
			return fmt.Errorf("stdio server: %w", err)
		}
	case "http":
		if strings.TrimSpace(cfg.Server.BearerToken) == "" {
			log.Printf("WARNING: HTTP server started without bearer_token on %s; set server.bearer_token or WEB_SEARCH_MCP_BEARER_TOKEN to restrict local access", cfg.Server.Addr)
		}
		log.Printf("%s %s listening on http://%s%s (health: http://%s/healthz, policy: %s, strategy: %s, proxy: %s)",
			mcpserver.ServerName, mcpserver.ServerVersion, cfg.Server.Addr, cfg.Server.Path, cfg.Server.Addr,
			cfg.Routing.Policy, cfg.Routing.SearchStrategy, netutil.RedactURL(cfg.Network.Proxy))
		if err := srv.ListenAndServeHTTP(ctx); err != nil {
			return fmt.Errorf("http server: %w", err)
		}
	default:
		return fmt.Errorf("unsupported transport: %q", cfg.Server.Transport)
	}
	return nil
}
