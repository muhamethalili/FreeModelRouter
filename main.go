// Command freemodelrouter runs an OpenAI-compatible chat router that pools
// keyless, non-OpenAI free model endpoints with rotation on failure.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"freemodelrouter/internal/endpoints"
	"freemodelrouter/internal/router"
	"freemodelrouter/internal/server"
	"freemodelrouter/internal/settings"
	"freemodelrouter/internal/webui"
)

var version = "dev"

// processStart is used to report startup time in the log line.
var processStart = time.Now()

func main() {
	var (
		addr           = flag.String("addr", envOr("FMR_ADDR", "127.0.0.1:8787"), "listen address (use :8787 to serve remotely behind a TLS proxy)")
		settingsPath   = flag.String("settings", "", "path to settings.json (default: per-user config directory)")
		endpointsFile  = flag.String("endpoints", "", "optional JSON file overriding the default endpoint pool")
		maxAttempts    = flag.Int("max-attempts", 4, "maximum upstream attempts per request")
		firstToken     = flag.Duration("first-token-timeout", 12*time.Second, "timeout waiting for response headers and the first token")
		connectTimeout = flag.Duration("connect-timeout", 5*time.Second, "upstream connect timeout")
		streamIdle     = flag.Duration("stream-idle-timeout", 20*time.Second, "maximum idle time between streamed tokens")
		requestTimeout = flag.Duration("request-timeout", 90*time.Second, "total time budget for one client request")
		baseCooldown   = flag.Duration("base-cooldown", 2*time.Second, "initial cooldown after a failure")
		maxCooldown    = flag.Duration("max-cooldown", 60*time.Second, "maximum exponential backoff cooldown")
		maxRetryAfter  = flag.Duration("max-retry-after", 30*time.Minute, "cap applied to upstream Retry-After values")
		showVersion    = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("freemodelrouter", version)
		return
	}

	poolEndpoints := endpoints.Default()
	if *endpointsFile != "" {
		b, err := os.ReadFile(*endpointsFile)
		if err != nil {
			log.Fatalf("reading endpoints file: %v", err)
		}
		var custom []router.Endpoint
		if err := json.Unmarshal(b, &custom); err != nil {
			log.Fatalf("parsing endpoints file: %v", err)
		}
		poolEndpoints = custom
	}

	cfg := router.DefaultConfig()
	cfg.MaxAttempts = *maxAttempts
	cfg.FirstTokenTimeout = *firstToken
	cfg.ConnectTimeout = *connectTimeout
	cfg.StreamIdleTimeout = *streamIdle
	cfg.RequestTimeout = *requestTimeout
	cfg.Pool.BaseCooldown = *baseCooldown
	cfg.Pool.MaxCooldown = *maxCooldown
	cfg.Pool.MaxRetryAfter = *maxRetryAfter

	pool := router.NewPool(poolEndpoints, cfg.Pool)
	rt := router.New(pool, cfg)

	settingsFile := *settingsPath
	if settingsFile == "" {
		settingsFile = settings.DefaultPath()
	}
	store := settings.NewStore(settingsFile)
	if err := server.ApplyStored(rt, store); err != nil {
		log.Printf("warning: could not load settings from %s: %v", settingsFile, err)
	}

	handler := server.New(rt, store, webui.Handler())

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("freemodelrouter %s listening on http://%s (endpoints=%d, startup_ms=%d)", version, ln.Addr().String(), len(poolEndpoints), time.Since(processStart).Milliseconds())
	log.Printf("open http://%s/ for the chat UI, or POST OpenAI-compatible requests to http://%s/v1/chat/completions", ln.Addr().String(), ln.Addr().String())

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		log.Printf("shutting down")
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
