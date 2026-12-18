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

	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/attestation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/cosign"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/governance"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/history"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identitybuild"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/jury"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/reputation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/vault"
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
	tools := map[string]server.Handler{
		"vector_get_utxos": wallet.ListUTxOs(client),
	}
	wallet.RegisterBuilds(tools, client, d)
	wallet.RegisterOps(tools, client, d)
	agents.Register(tools, client, d)
	history.Register(tools, client, d)
	identitybuild.Register(tools, client, d)
	attestation.Register(tools, client, d)
	delegation.Register(tools, client, d)
	cosign.Register(tools, client, d)
	vault.Register(tools, client, d)
	marketplace.RegisterReads(tools, client, d)
	marketplace.RegisterAdverts(tools, client, d)
	marketplace.RegisterPost(tools, client, d)
	marketplace.RegisterSpends(tools, client, d)
	marketplace.RegisterJobs(tools, client, d)
	reputation.Register(tools, client, d)
	if err := governance.Register(tools, client, d); err != nil {
		return err
	}
	if err := jury.Register(tools, client, d); err != nil {
		return err
	}
	jury.RegisterModule(tools, client, d)
	if len(tools) != 87 {
		return fmt.Errorf("incomplete tool set: registered %d of 87", len(tools))
	}
	h, err := server.New(os.LookupEnv, tools, map[string]server.QueuePolicy{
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
	slog.Info(fmt.Sprintf("Vector MCP Server listening on port %d", listener.Addr().(*net.TCPAddr).Port), "tools", len(tools), "ogmios_pool_size", poolSize)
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
