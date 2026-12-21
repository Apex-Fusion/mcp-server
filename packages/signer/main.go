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
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/audit"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/policy"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/stdio"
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
	if len(os.Args) > 1 && (os.Args[1] == "init-audit" || os.Args[1] == "migrate-audit") {
		return initializeAudit(os.Args[1:])
	}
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
	fmt.Fprintf(os.Stderr, "vector-mcp-signer ready. Key source: %s\nAudit log: %s\nInput resolution: %s\n", v.source, v.path, v.resolver.Description())
	if err := server.Run(context.Background(), stdio.New()); err != nil {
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
	raw = strings.TrimFunc(raw, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) })
	if raw == "" { // Matches BigInt('') in the previous signer; never raise an empty cap to its default.
		return new(big.Int), nil
	}
	// BigInt treats 010 as decimal, not octal. Base zero is safe only for
	// explicit prefixes. Go's digit separators are not valid in BigInt strings.
	base := 10
	if len(raw) > 2 && raw[0] == '0' && strings.ContainsAny(raw[1:2], "xXbBoO") && !strings.ContainsRune(raw, '_') {
		base = 0
	}
	n, ok := new(big.Int).SetString(raw, base)
	if !ok || n.Sign() < 0 {
		return nil, fmt.Errorf("invalid %s: expected a non-negative integer in lovelace", name)
	}
	return n, nil
}

func flag(name string) (bool, error) {
	switch strings.TrimSpace(os.Getenv(name)) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, fmt.Errorf("invalid %s: expected true or false", name)
	}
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
	path, implicit, err := auditPath()
	if err != nil {
		return nil, err
	}
	open := audit.Open
	if implicit {
		open = audit.OpenExisting
	}
	endpoint := strings.TrimSpace(os.Getenv("VECTOR_SIGNER_OGMIOS_URL"))
	var allowFallback, proxy bool
	if endpoint != "" {
		if allowFallback, err = flag("VECTOR_SIGNER_ALLOW_FALLBACK"); err != nil {
			return nil, err
		}
		if proxy, err = flag("VECTOR_SIGNER_USE_ENV_PROXY"); err != nil {
			return nil, err
		}
	}
	resolver, err := policy.NewResolver(endpoint, os.Getenv("NODE_EXTRA_CA_CERTS"), proxy)
	if err != nil {
		return nil, err
	}
	return &view{
		limits: policy.Limits{PerTx: perTx, Daily: daily, AllowFallback: allowFallback},
		path:   path, log: open(path), resolver: resolver,
	}, nil
}

// npm may remove the old log before the launcher runs. Never trust a missing
// default log to mean this wallet has not spent anything today.
func auditPath() (string, bool, error) {
	path := os.Getenv("VECTOR_SIGNER_AUDIT_LOG_PATH")
	implicit := path == ""
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, errors.New("set VECTOR_SIGNER_AUDIT_LOG_PATH to an absolute path")
		}
		path = filepath.Join(home, "vector-signer-audit-log.json")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", false, errors.New("invalid VECTOR_SIGNER_AUDIT_LOG_PATH")
	}
	return path, implicit, nil
}

func initializeAudit(args []string) error {
	var source string
	switch {
	case args[0] == "init-audit" && len(args) == 1:
	case args[0] == "migrate-audit" && len(args) == 2 && args[1] != "":
		source = args[1]
	default:
		return errors.New("usage: vector-mcp-signer init-audit | migrate-audit <saved-log>")
	}
	path, _, err := auditPath()
	if err != nil {
		return err
	}
	if err := audit.Initialize(context.Background(), path, source); err != nil {
		return fmt.Errorf("could not initialize audit log: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Audit log:", path)
	return nil
}
