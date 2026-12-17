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
	"syscall"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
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
	client := &provider.Client{
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		OgmiosURL: env("VECTOR_OGMIOS_URL", "https://ogmios.vector.testnet.apexfusion.org"),
		KoiosURL:  env("VECTOR_KOIOS_URL", "https://v2.koios.vector.testnet.apexfusion.org/"),
	}
	tools := map[string]server.Handler{
		"vector_get_utxos":                wallet.ListUTxOs(client),
		"vector_build_marketplace_accept": marketplace.Accept(client, d),
	}
	h, err := server.New(os.Getenv, tools)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", ":"+env("PORT", "3000"))
	if err != nil {
		return err
	}
	srv := http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	slog.Info(fmt.Sprintf("Vector MCP Server listening on port %d", listener.Addr().(*net.TCPAddr).Port), "tools", len(tools))
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		return srv.Shutdown(drain)
	}
}
