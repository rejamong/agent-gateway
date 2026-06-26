// Command agent-gateway is a personal, single-user HTTP service that wraps the
// Claude Code and Codex CLIs behind one local API. See agent-gateway-design.md.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
	"agent-gateway/internal/httpapi"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		log.Error("config load failed", "err", err)
		os.Exit(1)
	}

	// Verify the pinned CLIs and their flags before accepting traffic. Set
	// SKIP_STARTUP_VERIFY=1 only for local development against stub binaries.
	if os.Getenv("SKIP_STARTUP_VERIFY") != "1" {
		vctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		verr := gateway.Verify(vctx, cfg)
		cancel()
		if verr != nil {
			log.Error("startup verification failed", "err", verr)
			os.Exit(1)
		}
	}

	engine, err := gateway.NewEngine(cfg)
	if err != nil {
		log.Error("engine init failed", "err", err)
		os.Exit(1)
	}

	srv := httpapi.New(cfg, engine, log)
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: a run may legitimately last up to MAX_TIMEOUT_S; the
		// per-request deadline is enforced via context inside the handler.
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Info("listening",
			"addr", cfg.ListenAddr,
			"default_tool", cfg.DefaultTool,
			"max_concurrency", cfg.MaxConcurrency,
			"workspace_root", cfg.WorkspaceRoot)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(sctx)
}
