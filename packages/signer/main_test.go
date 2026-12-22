package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/bech32"
)

// Both caps are exact integers in each form that the 3.0.x signer read.
func TestSpendLimitForms(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	for _, tc := range []struct{ name, perTx, daily, wantPerTx, wantDaily string }{
		{"binary", "0b" + strconv.FormatInt(200001, 2), "0B" + strconv.FormatInt(300007, 2), "0.200001", "0.300007"},
		{"octal", "0O" + strconv.FormatInt(200001, 8), "0o" + strconv.FormatInt(300007, 8), "0.200001", "0.300007"},
		{"hexadecimal", "0x" + strconv.FormatInt(200001, 16), "0X" + strconv.FormatInt(300007, 16), "0.200001", "0.300007"},
		{"zero-padded is decimal", "0200001", "000300007", "0.200001", "0.300007"},
		{"surrounding space", " 200001\n", "\ufeff300007\t", "0.200001", "0.300007"},
		{"above float precision", "9007199254740993", "0x20000000000003", "9007199254.740993", "9007199254.740995"},
		{"empty is zero, not the default", "", "", "0.000000", "0.000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := start(t, key, filepath.Join(t.TempDir(), "audit.json"),
				"VECTOR_SIGNER_SPEND_LIMIT_PER_TX="+tc.perTx, "VECTOR_SIGNER_SPEND_LIMIT_DAILY="+tc.daily)
			contains(t, s.limits(), "Per transaction: "+tc.wantPerTx+" AP3X\nDaily:           "+tc.wantDaily+" AP3X\n")
		})
	}
}

// A bad configuration stops the start. Nothing goes to the protocol stream.
func TestStartupRefusals(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	log := "VECTOR_SIGNER_AUDIT_LOG_PATH=" + filepath.Join(t.TempDir(), "audit.json")
	with := func(variables ...string) []string { return slices.Concat(key.env, []string{log}, variables) }
	const perTx, daily = "VECTOR_SIGNER_SPEND_LIMIT_PER_TX", "VECTOR_SIGNER_SPEND_LIMIT_DAILY"
	for _, tc := range []struct {
		name   string
		env    []string
		reason string
	}{
		{"no key material", []string{log}, "No key material configured"},
		{"negative", with(perTx + "=-1"), perTx},
		{"fraction", with(perTx + "=1.5"), perTx},
		{"prefix without digits", with(perTx + "=0x"), perTx},
		{"sign before a prefix", with(perTx + "=-0x1"), perTx},
		{"digit separator", with(daily + "=1_000"), daily},
		{"digit separator after a prefix", with(daily + "=0x1_0"), daily},
		{"unit", with(daily + "=500 AP3X"), daily},
		{"unclear fallback switch", with("VECTOR_SIGNER_OGMIOS_URL=http://127.0.0.1:1", "VECTOR_SIGNER_ALLOW_FALLBACK=yes"), "VECTOR_SIGNER_ALLOW_FALLBACK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout, stderr, code := execute(t, tc.env)
			if code != 1 || stdout != "" || !strings.Contains(stderr, tc.reason) {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			for _, secret := range key.secrets {
				if strings.Contains(stderr, secret) {
					t.Fatal("stderr holds the private key")
				}
			}
		})
	}
}

var keygenOutput = regexp.MustCompile(`\A# Paste these two lines into the signer's env in your MCP client config\. Keep the key private\.\n` +
	`VECTOR_SIGNER_PRIVATE_KEY=(ed25519_sk1[0-9a-z]+)\nVECTOR_SIGNER_ADDRESS=(addr1v[0-9a-z]+)\n\n` +
	`# Send this address \(only this\) to whoever funds your key: (addr1v[0-9a-z]+)\n\z`)

func TestKeygen(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	work, home := t.TempDir(), t.TempDir()
	// An *os.File becomes descriptor 1 of the child. Another writer reads a pipe.
	keygen := func(stdout io.Writer) (int, string) {
		var stderr bytes.Buffer
		cmd := command(ctx, []string{"HOME=" + home}, "keygen")
		cmd.Dir, cmd.Stdout, cmd.Stderr = work, stdout, &stderr
		_ = cmd.Run() // The exit code gives the result.
		return cmd.ProcessState.ExitCode(), stderr.String()
	}

	var keys []string
	for range 2 {
		var stdout bytes.Buffer
		code, stderr := keygen(&stdout)
		match := keygenOutput.FindStringSubmatch(stdout.String())
		if code != 0 || stderr != "" || match == nil || match[2] != match[3] {
			t.Fatalf("exit %d, stderr %q, or stdout is not the documented text", code, stderr)
		}
		// The printed address is the enterprise address of the printed key.
		prefix, words, err := bech32.DecodeToBase256(match[1])
		if err != nil || prefix != "ed25519_sk" || len(words) != ed25519.SeedSize {
			t.Fatal("the printed key is not an ed25519_sk value")
		}
		public := ed25519.NewKeyFromSeed(words).Public().(ed25519.PublicKey)
		if match[2] != encodeBech32(t, "addr", append([]byte{0x61}, blake224(public)...)) {
			t.Fatal("the printed address does not belong to the printed key")
		}
		keys = append(keys, match[1])
	}
	if keys[0] == keys[1] {
		t.Fatal("two runs printed the same key")
	}
	for _, dir := range []string{work, home} {
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatalf("keygen wrote a file: %v %v", files, err)
		}
	}

	readOnly, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	reader, closedPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	defer closedPipe.Close()
	for _, stdout := range []*os.File{readOnly, closedPipe} {
		code, stderr := keygen(stdout)
		if code != 1 || stderr != "vector-mcp-signer keygen: could not write to stdout; run it again.\n" {
			t.Fatalf("stdout that refuses the write: exit %d, stderr %q", code, stderr)
		}
	}
}

// A missing default log can mean that npm removed it. Only init-audit and
// migrate-audit create that log, and neither command replaces one.
func TestDefaultLogNeedsInitOrMigration(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	home := t.TempDir()
	log := filepath.Join(home, "vector-signer-audit-log.json")
	cli := func(code int, args ...string) {
		t.Helper()
		if _, stderr, got := execute(t, []string{"HOME=" + home}, args...); got != code {
			t.Fatalf("%q: exit %d, want %d: %s", args, got, code, stderr)
		}
	}
	s := start(t, key, "", "HOME="+home, "VECTOR_SIGNER_SPEND_LIMIT_DAILY=200000")
	contains(t, s.sign(payment(key.address, 4_000_000)), "REFUSED. No audit log at "+log, "migrate-audit")

	dir := t.TempDir()
	saved, broken := filepath.Join(dir, "saved audit.json"), filepath.Join(dir, "broken.json")
	history := fmt.Appendf(nil, `[{"timestamp":%q,"txHash":%q,"decision":"signed","netOutflowLovelace":"200000","assetMovements":0}]`,
		time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), strings.Repeat("ab", 32))
	for path, content := range map[string][]byte{saved: history, broken: []byte("not a log")} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cli(1, "migrate-audit", broken)
	cli(1, "migrate-audit")
	cli(1, "init-audit", saved)
	absent(t, log)

	cli(0, "migrate-audit", saved)
	cli(1, "init-audit")
	cli(1, "migrate-audit", saved)
	if got, err := os.ReadFile(log); err != nil || !bytes.Equal(got, history) {
		t.Fatalf("the log is not the saved history: %v\n%s", err, got)
	}
	contains(t, s.sign(payment(key.address, 4_000_000)), "REFUSED. Net outflow 0.200000 AP3X exceeds the remaining daily budget of 0.000000 AP3X")

	// A new wallet starts with an empty log.
	home = t.TempDir()
	cli(0, "init-audit")
	fresh := start(t, key, "", "HOME="+home)
	contains(t, fresh.sign(payment(key.address, 4_000_000)), "# Signed")
	if got := decisions(t, filepath.Join(home, "vector-signer-audit-log.json")); !slices.Equal(got, []string{"signed 200000"}) {
		t.Fatal(got)
	}
}
