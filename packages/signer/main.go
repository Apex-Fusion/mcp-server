// The signer has one transport (stdio) and no submission path.
package main

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/audit"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/policy"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/wallet"
)

//go:embed package.json
var manifest []byte

func main() {
	if len(os.Args) > 1 && os.Args[1] == "keygen" {
		// Handle a closed pipe as a failed write, not a successful key export.
		signal.Ignore(syscall.SIGPIPE)
		if err := wallet.Generate(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "vector-mcp-signer keygen: could not write to stdout; run it again.")
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "vector-mcp-signer:", err)
		os.Exit(1)
	}
}

func run() error {
	id, err := wallet.Load()
	if err != nil {
		return err
	}
	v, err := settings()
	if err != nil {
		return err
	}
	v.address, v.keyHash, v.publicKey, v.source = id.Address, id.KeyHash, hex.EncodeToString(id.PublicKey), id.Description
	var pkg struct{ Version string }
	if err := json.Unmarshal(manifest, &pkg); err != nil {
		return err
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "vector-mcp-signer", Version: pkg.Version}, &mcp.ServerOptions{
		Logger:       slog.New(slog.DiscardHandler),
		Capabilities: &mcp.ServerCapabilities{},
	})
	registerReadOnly(server, v)
	registerSign(server, v, id)
	fmt.Fprintf(os.Stderr, "vector-mcp-signer ready. Key source: %s\nAudit log: %s\nInput resolution: %s\n", v.source, v.path, v.resolution)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		// A transport error can contain part of a client's request.
		return errors.New("MCP stdio connection failed")
	}
	return nil
}

func limit(name string, fallback int64) (*big.Int, error) {
	raw, set := os.LookupEnv(name)
	if !set {
		return big.NewInt(fallback), nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" { // Matches BigInt('') in the previous signer; never raise an empty cap to its default.
		return new(big.Int), nil
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok || n.Sign() < 0 {
		return nil, fmt.Errorf("invalid %s: expected a non-negative integer in lovelace", name)
	}
	return n, nil
}

func settings() (*view, error) {
	perTx, err := limit("VECTOR_SIGNER_SPEND_LIMIT_PER_TX", 100_000_000)
	if err != nil {
		return nil, err
	}
	daily, err := limit("VECTOR_SIGNER_SPEND_LIMIT_DAILY", 500_000_000)
	if err != nil {
		return nil, err
	}
	// The npx launcher supplies the original install-relative default. A
	// standalone binary has no npm install tree and can move after an upgrade.
	path := os.Getenv("VECTOR_SIGNER_AUDIT_LOG_PATH")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, errors.New("set VECTOR_SIGNER_AUDIT_LOG_PATH to an absolute path")
		}
		path = filepath.Join(home, "vector-signer-audit-log.json")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, errors.New("invalid VECTOR_SIGNER_AUDIT_LOG_PATH")
	}
	endpoint := strings.TrimSpace(os.Getenv("VECTOR_SIGNER_OGMIOS_URL"))
	description := "off (VECTOR_SIGNER_OGMIOS_URL is not set)"
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return nil, errors.New("invalid VECTOR_SIGNER_OGMIOS_URL: expected an http:// or https:// URL")
		}
		description = "on (Ogmios at " + u.Host + ")"
	}
	return &view{
		limits: policy.Limits{PerTx: perTx, Daily: daily}, path: path, log: audit.Open(path),
		endpoint: endpoint, resolution: description,
	}, nil
}
