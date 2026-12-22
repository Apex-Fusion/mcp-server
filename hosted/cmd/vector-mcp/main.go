package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/tools"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/wallet"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := serve(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func serve() error {
	d, err := deployment.Load(os.Getenv)
	if err != nil {
		return err
	}
	poolSize, err := strconv.Atoi(env("VECTOR_OGMIOS_WS_POOL_SIZE", "0"))
	if err != nil || poolSize < 0 || poolSize > 32 {
		return errors.New("VECTOR_OGMIOS_WS_POOL_SIZE must be an integer from 0 to 32")
	}
	client, err := provider.NewClient(
		&http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		env("VECTOR_OGMIOS_URL", "https://ogmios.vector.testnet.apexfusion.org"),
		env("VECTOR_KOIOS_URL", "https://v2.koios.vector.testnet.apexfusion.org/"),
		poolSize,
	)
	if err != nil {
		return err
	}
	defer client.Close()
	handlers, err := tools.Load(client, d)
	if err != nil {
		return err
	}
	h, err := server.New(os.LookupEnv, handlers, map[string]server.QueuePolicy{
		"vector_await_transaction":    wallet.ConfirmationQueue,
		"vector_marketplace_send_job": marketplace.SendQueue,
	})
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", ":"+env("PORT", "3000"))
	if err != nil {
		return err
	}
	defer listener.Close()
	private, err := net.Listen("tcp", env("VECTOR_METRICS_ADDR", "127.0.0.1:9090"))
	if err != nil {
		return fmt.Errorf("cannot bind metrics listener: %w", err)
	}
	defer private.Close()
	control := http.NewServeMux()
	control.HandleFunc("/metrics", h.Metrics)
	control.Handle("GET /readyz", readiness(client, d))
	metrics := http.Server{Handler: control, ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	defer metrics.Close()
	srv := http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 2)
	go func() { done <- metrics.Serve(private) }()
	go func() { done <- srv.Serve(listener) }()
	slog.Info(fmt.Sprintf("Vector MCP Server listening on port %d", listener.Addr().(*net.TCPAddr).Port), "tools", len(handlers), "ogmios_pool_size", poolSize)
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		h.Drain()
		drain, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		return srv.Shutdown(drain)
	}
}
