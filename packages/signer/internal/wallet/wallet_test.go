package wallet

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blinklabs-io/bursa/bip32"
	"github.com/blinklabs-io/go-bip39"
	"github.com/btcsuite/btcd/btcutil/bech32"
)

func TestMnemonicWallets(t *testing.T) {
	t.Setenv("VECTOR_SIGNER_PRIVATE_KEY", "incomplete key pair")
	t.Setenv("VECTOR_SIGNER_ADDRESS", "")
	t.Setenv("VECTOR_SIGNER_ACCOUNT_INDEX", " 2 ")
	for _, size := range []int{16, 20, 24, 28, 32} {
		t.Run(fmt.Sprint(size*3/4), func(t *testing.T) {
			entropy := make([]byte, size)
			phrase, err := bip39.NewMnemonic(entropy)
			if err != nil {
				t.Fatal(err)
			}
			phrase = "\ufeff\t" + strings.ReplaceAll(strings.ToUpper(phrase), " ", "\u00a0\n") + "\n"
			path := filepath.Join(t.TempDir(), "mnemonic")
			t.Setenv("VECTOR_SIGNER_MNEMONIC_FILE", path)
			if size == 28 {
				t.Setenv("VECTOR_SIGNER_MNEMONIC", "")
				t.Setenv("VECTOR_SIGNER_ACCOUNT_INDEX", "0x2")
				if err := os.WriteFile(path, []byte(phrase), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				// An inline mnemonic wins even when the file path is stale.
				t.Setenv("VECTOR_SIGNER_MNEMONIC", phrase)
			}

			account := bip32.FromBip39Entropy(entropy, nil).Derive(1852 | 1<<31).Derive(1815 | 1<<31).Derive(2 | 1<<31)
			payment := bip32.PublicKey(account.Derive(0).Derive(0).PublicKey())
			stake := bip32.PublicKey(account.Derive(2).Derive(0).PublicKey())
			payload := append(append([]byte{1}, payment.Hash()...), stake.Hash()...)
			wantAddress := encodeTestValue(t, "addr", payload)
			id, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if id.Address != wantAddress || id.KeyHash != hex.EncodeToString(payment.Hash()) || !bytes.Equal(id.PublicKey, payment) {
				t.Fatalf("wrong payment identity for account 2: %s", id.Address)
			}
			hash := [32]byte{3, 1, 4}
			signature, err := id.Sign(hash)
			if err != nil || !ed25519.Verify(ed25519.PublicKey(payment), hash[:], signature) {
				t.Fatal("the account payment key did not sign the hash")
			}
		})
	}

	if _, err := deriveIdentity(strings.TrimSpace(strings.Repeat("abandon ", 12)), 2); err == nil {
		t.Fatal("accepted a mnemonic with an invalid checksum")
	}
	sensitive := "synthetic-word-that-must-not-appear-in-errors"
	if _, err := deriveIdentity(strings.Repeat("abandon ", 11)+sensitive, 2); err == nil || strings.Contains(err.Error(), sensitive) {
		t.Fatal("accepted an unknown word or included it in the error")
	}
	if _, err := parseAccountIndex("2147483648"); !errors.Is(err, errAccountIndex) {
		t.Fatal("accepted an account index outside the hardened index space")
	}
}

func TestRawSigningFormats(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	private := ed25519.NewKeyFromSeed(seed)
	public := bip32.PublicKey(private.Public().(ed25519.PublicKey))
	address := encodeTestValue(t, "addr", append([]byte{0x61}, public.Hash()...))
	// The expanded form of the same public test seed: clamped left half
	// followed by the right half of its SHA-512 digest.
	expanded, err := hex.DecodeString("5046adc1dba838867b2bbbfdd0c3423e58b57970b5267a90f57960924a87f156" +
		"0a6a85eaa642dac835424b5d7c8d637c00408c7a73da672b7f498521420b6dd3")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VECTOR_SIGNER_MNEMONIC", "invalid inline mnemonic")
	t.Setenv("VECTOR_SIGNER_ACCOUNT_INDEX", "not an account")
	t.Setenv("VECTOR_SIGNER_ADDRESS", "\t"+address+"\n")
	hash := [32]byte{3, 1, 4}
	want := ed25519.Sign(private, hash[:])
	for _, tc := range []struct {
		hrp string
		key []byte
	}{
		{"ed25519_sk", seed},
		{"ed25519e_sk", expanded},
	} {
		t.Run(tc.hrp, func(t *testing.T) {
			t.Setenv("VECTOR_SIGNER_PRIVATE_KEY", "\t"+encodeTestValue(t, tc.hrp, tc.key)+"\n")
			id, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			got, err := id.Sign(hash)
			if err != nil || !bytes.Equal(got, want) || !bytes.Equal(id.PublicKey, public) {
				t.Fatal("the raw key did not produce the expected Ed25519 signature")
			}
		})
	}
	if _, err := loadRawKey(encodeTestValue(t, "ed25519e_sk", private), address); err == nil {
		t.Fatal("accepted a seed and public key as a raw extended key")
	}
}

func TestRawPaymentCredential(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	public := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	key := encodeTestValue(t, "ed25519_sk", seed)
	hash := bip32.PublicKey(public).Hash()
	other := bytes.Clone(hash)
	other[0] ^= 1
	for _, tc := range []struct {
		name   string
		header byte
		hash   []byte
		stake  []byte
		valid  bool
	}{
		{"base with script stake", 0x21, hash, make([]byte, 28), true},
		{"legacy pointer", 0x41, hash, []byte{0x81, 0x00, 0x1b, 0x03}, true},
		{"padded pointer", 0x41, hash, []byte{0x80, 0x81, 0x98, 0xbd, 0x43, 0x80, 0x1b, 0x80, 0x03}, true},
		{"excess pointer groups", 0x41, hash, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0, 0, 0}, false},
		{"pointer index overflow", 0x41, hash, []byte{1, 0x84, 0x80, 0, 0}, false},
		{"key mismatch", 0x61, other, nil, false},
		{"testnet with mainnet prefix", 0x60, hash, nil, false},
		{"script payment credential", 0x71, hash, nil, false},
		{"truncated base address", 0x01, hash, nil, false},
		{"truncated pointer", 0x41, hash, []byte{0x00, 0x00, 0x81}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := append(append([]byte{tc.header}, tc.hash...), tc.stake...)
			_, err := loadRawKey(key, encodeTestValue(t, "addr", payload))
			if (err == nil) != tc.valid {
				t.Fatalf("accepted = %t, want %t", err == nil, tc.valid)
			}
		})
	}
}

func TestGenerate(t *testing.T) {
	var out bytes.Buffer
	if err := Generate(&out); err != nil {
		t.Fatal(err)
	}
	var key, address string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "VECTOR_SIGNER_PRIVATE_KEY="); ok {
			key = value
		}
		if value, ok := strings.CutPrefix(line, "VECTOR_SIGNER_ADDRESS="); ok {
			address = value
		}
	}
	if !strings.HasPrefix(key, "ed25519_sk1") || !strings.HasPrefix(address, "addr1v") {
		t.Fatal("keygen did not return a raw key and mainnet enterprise address")
	}
	if _, err := loadRawKey(key, address); err != nil {
		t.Fatal(err)
	}
	if err := Generate(writerFunc(func(p []byte) (int, error) { return len(p) - 1, nil })); err == nil {
		t.Fatal("keygen accepted a short write")
	}
	const diagnostic = "writer message with sensitive data"
	if err := Generate(writerFunc(func([]byte) (int, error) { return 0, errors.New(diagnostic) })); err == nil || strings.Contains(err.Error(), diagnostic) {
		t.Fatal("keygen accepted a failed write or exposed the writer's message")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func encodeTestValue(t *testing.T, hrp string, data []byte) string {
	t.Helper()
	encoded, err := bech32.EncodeFromBase256(hrp, data)
	if err != nil {
		t.Fatal("could not encode the test value")
	}
	return encoded
}
