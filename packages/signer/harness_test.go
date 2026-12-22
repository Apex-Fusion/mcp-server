// Tests of the signer as a process. TestMain runs main() in a child of the test
// binary, so each test talks to the real command over real descriptors.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/bursa/bip32"
	"github.com/blinklabs-io/go-bip39"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/fxamacker/cbor/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/crypto/blake2b"
)

const childVariable = "SIGNER_TEST_CHILD"

var testBinary string

func TestMain(m *testing.M) {
	if os.Getenv(childVariable) != "" {
		main()
		os.Exit(0)
	}
	var err error
	if testBinary, err = os.Executable(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// command runs the signer with env and with nothing from this process.
func command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, testBinary, args...)
	// Without GORACE, a -race child sleeps for one second before it exits.
	// Without GOCOVERDIR, a -cover child writes a warning to stderr.
	cmd.Env = append([]string{childVariable + "=1", "GORACE=atexit_sleep_ms=0", "GOCOVERDIR=" + os.Getenv("GOCOVERDIR")}, env...)
	return cmd
}

// execute runs the signer to its end. Its stdin is empty.
func execute(t *testing.T, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out, diagnostics bytes.Buffer
	cmd := command(ctx, env, args...)
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return out.String(), diagnostics.String(), cmd.ProcessState.ExitCode()
}

// testKey is a signer key that the test knows.
type testKey struct {
	env     []string
	private ed25519.PrivateKey // raw keys only
	public  []byte
	hash    []byte   // blake2b-224 of public
	address []byte   // the address of the signer
	text    string   // the same address in bech32
	secrets []string // patterns that no answer and no stderr may match
}

func rawKey(t *testing.T, fill byte) testKey {
	t.Helper()
	seed := bytes.Repeat([]byte{fill}, ed25519.SeedSize)
	private := ed25519.NewKeyFromSeed(seed)
	k := testKey{private: private, public: private.Public().(ed25519.PublicKey)}
	k.hash = blake224(k.public)
	k.address = append([]byte{0x61}, k.hash...)
	k.text = encodeBech32(t, "addr", k.address)
	secret := encodeBech32(t, "ed25519_sk", seed)
	k.env = []string{"VECTOR_SIGNER_PRIVATE_KEY=" + secret, "VECTOR_SIGNER_ADDRESS=" + k.text}
	k.secrets = []string{secret, hex.EncodeToString(seed)}
	return k
}

// mnemonicKey derives the first account of a public BIP39 phrase on its own, so
// that the test knows which private key must stay in the signer.
func mnemonicKey(t *testing.T) testKey {
	t.Helper()
	// No word of this phrase is in a normal answer.
	const phrase = "legal winner thank year wave sausage worth useful legal winner thank yellow"
	file := filepath.Join(t.TempDir(), "mnemonic")
	if err := os.WriteFile(file, []byte(phrase+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entropy, err := bip39.EntropyFromMnemonic(phrase)
	if err != nil {
		t.Fatal(err)
	}
	account := bip32.FromBip39Entropy(entropy, nil)
	for _, index := range []uint32{1852, 1815, 0} {
		account = account.Derive(bip32.HardenedIndex(index))
	}
	payment, stake := account.Derive(0).Derive(0), account.Derive(2).Derive(0)
	k := testKey{env: []string{"VECTOR_SIGNER_MNEMONIC_FILE=" + file}, public: payment.PublicKey()}
	k.hash = blake224(k.public)
	k.address = slices.Concat([]byte{0x01}, k.hash, blake224(stake.PublicKey()))
	k.text = encodeBech32(t, "addr", k.address)
	k.secrets = []string{
		`\b(` + strings.Join(strings.Fields(phrase), "|") + `)\b`,
		hex.EncodeToString(payment[:32]), hex.EncodeToString(payment[32:64]),
		encodeBech32(t, "ed25519e_sk", payment[:64]),
	}
	return k
}

func blake224(data []byte) []byte {
	h, _ := blake2b.New(28, nil) // 28 is a permitted size.
	h.Write(data)
	return h.Sum(nil)
}

func encodeBech32(t *testing.T, prefix string, data []byte) string {
	t.Helper()
	text, err := bech32.EncodeFromBase256(prefix, data)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// A script address: nobody's key, and never the address of a signer.
var stranger = append([]byte{0x71}, bytes.Repeat([]byte{0x33}, 28)...)

var canonical, _ = cbor.CoreDetEncOptions().EncMode()

func encode(value any) []byte {
	data, err := canonical.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

// utxo is an output reference. The transaction hash is id, repeated.
type utxo struct {
	id    byte
	index uint64
}

func (u utxo) hash() []byte { return bytes.Repeat([]byte{u.id}, 32) }

func inputSet(refs ...utxo) cbor.Tag {
	items := make([]any, len(refs))
	for i, ref := range refs {
		items[i] = []any{ref.hash(), ref.index}
	}
	return cbor.Tag{Number: 258, Content: items}
}

type output struct {
	_        struct{} `cbor:",toarray"`
	Address  []byte
	Lovelace uint64
}

func to(address []byte, lovelace uint64) output { return output{Address: address, Lovelace: lovelace} }

// transaction builds an unsigned transaction. extra adds other body fields.
func transaction(inputs []utxo, outputs []output, fee uint64, extra map[uint64]any) string {
	body := map[uint64]any{0: inputSet(inputs...), 1: outputs, 2: fee}
	for field, value := range extra {
		body[field] = value
	}
	return hex.EncodeToString(encode([]any{body, map[uint64]any{}, true, nil}))
}

// payment spends one input on one output, with a fee of 0.2 AP3X.
func payment(address []byte, lovelace uint64) string {
	return transaction([]utxo{{0xaa, 0}}, []output{to(address, lovelace)}, 200_000, nil)
}

// parts returns body, witness set, validity flag and auxiliary data as written.
func parts(t *testing.T, tx string) []cbor.RawMessage {
	t.Helper()
	data, err := hex.DecodeString(tx)
	var items []cbor.RawMessage
	if err != nil || cbor.Unmarshal(data, &items) != nil || len(items) != 4 {
		t.Fatalf("not a transaction: %s", tx)
	}
	return items
}

func bodyHash(t *testing.T, tx string) []byte {
	t.Helper()
	hash := blake2b.Sum256(parts(t, tx)[0])
	return hash[:]
}

// vkeys returns the vkey witnesses of a transaction, each as written.
func vkeys(t *testing.T, tx string) []cbor.RawMessage {
	t.Helper()
	var set map[uint64]cbor.RawMessage
	var witnesses []cbor.RawMessage
	if err := cbor.Unmarshal(parts(t, tx)[1], &set); err != nil {
		t.Fatal(err)
	}
	if err := cbor.Unmarshal(set[0], &witnesses); err != nil {
		t.Fatal(err)
	}
	return witnesses
}

// verified reports whether a witness is the signature of key over this body.
func verified(witness cbor.RawMessage, key, hash []byte) bool {
	var pair [][]byte
	return cbor.Unmarshal(witness, &pair) == nil && len(pair) == 2 &&
		bytes.Equal(pair[0], key) && ed25519.Verify(key, hash, pair[1])
}

var signedBlock = regexp.MustCompile("```\n([0-9a-f]+)\n```")

func signedCBOR(t *testing.T, answer string) string {
	t.Helper()
	match := signedBlock.FindStringSubmatch(answer)
	if match == nil {
		t.Fatalf("no signed transaction in:\n%s", answer)
	}
	return match[1]
}

// session is one signer process with an MCP client on its stdio.
type session struct {
	t      *testing.T
	client *mcp.ClientSession
	secret *regexp.Regexp
}

// start runs a signer with this key and audit log. An empty log selects the
// default in HOME. At the end of the test the signer must stop cleanly.
func start(t *testing.T, key testKey, log string, env ...string) *session {
	t.Helper()
	// Not t.Context: it ends before the cleanup closes the process.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := command(ctx, slices.Concat(key.env, []string{"VECTOR_SIGNER_AUDIT_LOG_PATH=" + log}, env))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "signer-test", Version: "1"}, nil)
	connected, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		cancel()
		t.Fatalf("the signer did not start: %v\n%s", err, &stderr)
	}
	s := &session{t: t, client: connected, secret: regexp.MustCompile("(?i)" + strings.Join(key.secrets, "|"))}
	t.Cleanup(func() {
		defer cancel()
		if err := connected.Close(); err != nil {
			t.Errorf("the signer did not stop cleanly: %v", err)
		}
		s.keptSecrets("stderr", stderr.String())
	})
	return s
}

// keptSecrets reports whether text holds no key material. It does not print the text.
func (s *session) keptSecrets(where, text string) bool {
	s.t.Helper()
	if s.secret.MatchString(text) {
		s.t.Errorf("secret key material in %s", where)
		return false
	}
	return true
}

// answer calls one tool and checks its text for secrets. It does not stop the
// test, so other goroutines can use it.
func (s *session) answer(tool string, arguments any) (string, bool) {
	s.t.Helper()
	result, err := s.client.CallTool(s.t.Context(), &mcp.CallToolParams{Name: "vector_signer_" + tool, Arguments: arguments})
	if err != nil || len(result.Content) != 1 {
		s.t.Errorf("%s: no single answer: %v", tool, err)
		return "", true
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		s.t.Errorf("%s: the answer is not text", tool)
		return "", true
	}
	if !s.keptSecrets("the answer of "+tool, content.Text) {
		return "<withheld>", result.IsError // A later failure must not print it.
	}
	return content.Text, result.IsError
}

func (s *session) call(tool string, arguments any) string {
	s.t.Helper()
	text, isError := s.answer(tool, arguments)
	if isError {
		s.t.Fatalf("%s failed: %s", tool, text)
	}
	return text
}

func (s *session) sign(tx string) string {
	s.t.Helper()
	return s.call("sign", map[string]any{"txCbor": tx})
}

func (s *session) preview(tx string) string {
	s.t.Helper()
	return s.call("decode_transaction", map[string]any{"txCbor": tx})
}

func (s *session) limits() string {
	s.t.Helper()
	return s.call("get_spend_limits", nil)
}

func contains(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, part := range wanted {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %q in:\n%s", part, text)
		}
	}
}

// decisions returns "decision outflow" for each entry of the audit log file.
func decisions(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct{ Decision, NetOutflowLovelace string }
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, len(entries))
	for i, entry := range entries {
		lines[i] = entry.Decision + " " + entry.NetOutflowLovelace
	}
	return lines
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s must not exist: %v", path, err)
	}
}
