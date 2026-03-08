// Command server is the entrypoint for the ai-tool-runner HTTP service.
//
// Usage:
//
//	ai-tool-runner [flags]
//
// Flags:
//
//	-config      path to tools.json (default: configs/tools.json)
//	-log         path to JSONL execution log (default: logs/executions.jsonl)
//	-addr        listen address (default: :8080)
//	-queue-size  task queue buffer depth (default: 64)
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/example/ai-tool-runner/internal/api"
	"github.com/example/ai-tool-runner/internal/executor"
	"github.com/example/ai-tool-runner/internal/logger"
	"github.com/example/ai-tool-runner/internal/queue"
	"github.com/example/ai-tool-runner/internal/registry"
	"github.com/example/ai-tool-runner/internal/sandbox"
)

func main() {
	// ---- flags ----
	var (
		configPath = flag.String("config", "configs/tools.json", "path to tool configuration file")
		logPath    = flag.String("log", "logs/executions.jsonl", "path to JSONL execution log")
		addr       = flag.String("addr", ":8080", "HTTP listen address")
		queueSize  = flag.Int("queue-size", 64, "task queue buffer size")
	)
	flag.Parse()

	// ---- structured logger ----
	sl := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(sl)

	// ---- ensure log directory exists ----
	if err := os.MkdirAll("logs", 0o750); err != nil {
		sl.Error("create logs dir", "err", err)
		os.Exit(1)
	}

	// ---- registry ----
	reg, err := registry.New(*configPath)
	if err != nil {
		sl.Error("load registry", "err", err)
		os.Exit(1)
	}
	sl.Info("registry loaded", "tools", reg.Len(), "config", *configPath)

	// ---- sandbox ----
	// Build the allowlist from every command in the registry so the sandbox
	// mirrors the registry exactly — no extra configuration needed.
	var allowedCmds []string
	for _, t := range reg.List() {
		allowedCmds = append(allowedCmds, t.Command)
	}
	sb := sandbox.New(allowedCmds)

	// ---- executor ----
	exec := executor.New(sb)

	// ---- execution logger ----
	appLog, err := logger.New(*logPath)
	if err != nil {
		sl.Error("open execution logger", "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := appLog.Close(); err != nil {
			sl.Warn("close logger", "err", err)
		}
	}()

	// ---- graceful shutdown context ----
	// NotifyContext cancels ctx on SIGINT / SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// ---- task queue ----
	q := queue.New(exec, *queueSize)
	q.Start(ctx)

	// ---- HTTP server ----
	handler := api.New(reg, exec, q, appLog, sl)
	srv := &http.Server{
		Addr:    *addr,
		Handler: handler,

		// Timeouts defend against slow-loris style attacks on the HTTP layer.
		// Note: WriteTimeout must be generous because tools can be long-running.
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}

	// Start accepting connections in a background goroutine.
	go func() {
		sl.Info("server started", "addr", *addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			sl.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	// ---- wait for shutdown signal ----
	<-ctx.Done()
	sl.Info("shutdown signal received")

	// Allow 30 seconds for in-flight requests to complete.
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutCtx); err != nil {
		sl.Error("graceful shutdown failed", "err", err)
	}

	// Drain the task queue after the HTTP server has stopped accepting new requests.
	q.Stop()

	sl.Info("server stopped")
	fmt.Println()
}
