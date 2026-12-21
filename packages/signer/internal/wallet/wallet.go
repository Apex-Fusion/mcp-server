package wallet

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/blinklabs-io/bursa/bip32"
	"github.com/blinklabs-io/go-bip39"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	addr "github.com/Apex-Fusion/mcp-server/packages/signer/internal/address"
)

const (
	maxMnemonicBytes = 4096
	normalKeyHRP     = "ed25519_sk"
	extendedKeyHRP   = "ed25519e_sk"
	extendedKeySize  = 64
	maxEncodedKeyLen = len(extendedKeyHRP) + 1 + (extendedKeySize*8+4)/5 + 6
)

var (
	errInvalidKey      = errors.New("Invalid private key: expected a bech32 ed25519_sk / ed25519e_sk value.")
	errInvalidMnemonic = errors.New("Mnemonic could not be derived into a wallet: Invalid mnemonic")
	errLongMnemonic    = errors.New("Invalid mnemonic: the input exceeds 4096 bytes.")
	errReadMnemonic    = errors.New("Could not read VECTOR_SIGNER_MNEMONIC_FILE.")
	errAccountIndex    = errors.New("Invalid VECTOR_SIGNER_ACCOUNT_INDEX: expected an integer between 0 and 2147483647.")
)

// Identity holds public data and an offline payment signing function.
type Identity struct {
	Address     string
	Description string
	KeyHash     string
	PublicKey   []byte

	// Keep the key in the function, not in a field that fmt can print.
	sign func([]byte) []byte
}

// Load selects the key source in configuration order, with no fallback after
// selecting a source. Only mnemonic sources use the HD account index.
func Load() (*Identity, error) {
	if key, address := os.Getenv("VECTOR_SIGNER_PRIVATE_KEY"), os.Getenv("VECTOR_SIGNER_ADDRESS"); key != "" && address != "" {
		return loadRawKey(key, address)
	}
	mnemonic := os.Getenv("VECTOR_SIGNER_MNEMONIC")
	if mnemonic == "" {
		path := os.Getenv("VECTOR_SIGNER_MNEMONIC_FILE")
		if path == "" {
			return nil, errors.New("No key material configured. Set one of: VECTOR_SIGNER_MNEMONIC_FILE (recommended), VECTOR_SIGNER_MNEMONIC, or VECTOR_SIGNER_PRIVATE_KEY together with VECTOR_SIGNER_ADDRESS.")
		}
		contents, err := readMnemonicFile(path)
		if err != nil {
			return nil, err
		}
		mnemonic = string(contents)
		clear(contents)
	}
	account, err := parseAccountIndex(os.Getenv("VECTOR_SIGNER_ACCOUNT_INDEX"))
	if err != nil {
		return nil, err
	}
	return deriveIdentity(mnemonic, account)
}

// Sign returns the Ed25519 signature of the exact transaction body hash.
func (id *Identity) Sign(hash [32]byte) ([]byte, error) {
	if id == nil || id.sign == nil {
		return nil, errors.New("Signing identity is not initialized.")
	}
	return id.sign(hash[:]), nil
}

func loadRawKey(text, address string) (*Identity, error) {
	text = strings.TrimFunc(text, configSpace)
	if len(text) > maxEncodedKeyLen || !strings.HasPrefix(text, "ed25519") {
		return nil, errInvalidKey
	}
	hrp, key := decodeBech32(text)
	defer clear(key)

	var public []byte
	var sign func([]byte) []byte
	switch hrp {
	case normalKeyHRP:
		if len(key) != ed25519.SeedSize {
			return nil, errInvalidKey
		}
		private := ed25519.NewKeyFromSeed(key)
		public = private.Public().(ed25519.PublicKey)
		sign = func(message []byte) []byte { return ed25519.Sign(private, message) }
	case extendedKeyHRP:
		// The payload is a clamped scalar followed by a nonce prefix, not a
		// Go Ed25519 private key (seed followed by the public key).
		if len(key) != extendedKeySize || key[0]&7 != 0 || key[31]&0xc0 != 0x40 {
			return nil, errInvalidKey
		}
		// Bursa represents the expanded key with a trailing 32-byte chain
		// code. Neither public key calculation nor signing uses that code.
		private := make(bip32.XPrv, extendedKeySize+32)
		copy(private, key)
		public, sign = private.PublicKey(), private.Sign
	default:
		return nil, errInvalidKey
	}

	address = strings.TrimFunc(address, configSpace)
	credential, ok := addr.PaymentKeyHash(address)
	if !ok || credential == "" || !strings.HasPrefix(address, "addr1") {
		return nil, errors.New("Invalid address: expected a mainnet bech32 addr1 payment key address.")
	}
	keyHash := hex.EncodeToString(bip32.PublicKey(public).Hash())
	if credential != keyHash {
		return nil, errors.New("Invalid address: the payment credential does not match the signing key.")
	}
	return &Identity{
		Address:     address,
		Description: "raw private key",
		KeyHash:     keyHash,
		PublicKey:   public,
		sign:        sign,
	}, nil
}

func readMnemonicFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errReadMnemonic
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxMnemonicBytes+1))
	if err != nil {
		clear(contents)
		return nil, errReadMnemonic
	}
	if len(contents) > maxMnemonicBytes {
		clear(contents)
		return nil, errLongMnemonic
	}
	return contents, nil
}

func parseAccountIndex(text string) (uint32, error) {
	text = strings.TrimFunc(text, configSpace)
	if text == "" {
		return 0, nil
	}
	if strings.ContainsRune(text, '_') {
		return 0, errAccountIndex
	}
	// Keep the Number(...) forms used by the earlier signer, but do not
	// allow an account index to overflow the 31-bit hardened index space.
	if len(text) > 2 && text[0] == '0' && strings.ContainsRune("bBoOxX", rune(text[1])) {
		if n, err := strconv.ParseUint(text, 0, 31); err == nil {
			return uint32(n), nil
		}
	} else if !strings.ContainsAny(text, "xXpP") {
		if n, err := strconv.ParseFloat(text, 64); err == nil && n >= 0 && n < 1<<31 && n == math.Trunc(n) {
			return uint32(n), nil
		}
	}
	return 0, errAccountIndex
}

func configSpace(r rune) bool {
	// Match ECMAScript whitespace, including a UTF-8 BOM in mnemonic files.
	return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
}

func deriveIdentity(mnemonic string, account uint32) (*Identity, error) {
	if len(mnemonic) > maxMnemonicBytes {
		return nil, errLongMnemonic
	}
	words := strings.FieldsFunc(mnemonic, configSpace)
	if len(words) < 12 || len(words) > 24 || len(words)%3 != 0 {
		return nil, errors.New("Invalid mnemonic: expected 12, 15, 18, 21 or 24 words.")
	}
	lower := cases.Lower(language.Und)
	for i, word := range words {
		words[i] = norm.NFKD.String(lower.String(word))
		if _, ok := bip39.GetWordIndex(words[i]); !ok {
			return nil, errInvalidMnemonic
		}
	}
	entropy, err := bip39.EntropyFromMnemonic(strings.Join(words, " "))
	if errors.Is(err, bip39.ErrChecksumIncorrect) {
		return nil, errors.New("Mnemonic could not be derived into a wallet: Invalid mnemonic checksum")
	}
	if err != nil {
		return nil, errInvalidMnemonic
	}

	// Lucid uses the Icarus root, the first external payment key, and the
	// first stake key of the same CIP-1852 account.
	accountKey := bip32.FromBip39Entropy(entropy, nil)
	clear(entropy)
	for _, index := range [...]uint32{1852, 1815, account} {
		child := accountKey.Derive(bip32.HardenedIndex(index))
		clear(accountKey)
		accountKey = child
	}
	payment := deriveRole(accountKey, 0)
	stake := deriveRole(accountKey, 2)
	clear(accountKey)
	stakeHash := bip32.PublicKey(stake.PublicKey()).Hash()
	clear(stake)

	public := payment.PublicKey()
	keyHash := bip32.PublicKey(public).Hash()
	address, err := encodeAddress(keyHash, stakeHash)
	if err != nil {
		clear(payment)
		return nil, err
	}
	clear(payment[extendedKeySize:])
	return &Identity{
		Address:     address,
		Description: "mnemonic (account index " + strconv.FormatUint(uint64(account), 10) + ")",
		KeyHash:     hex.EncodeToString(keyHash),
		PublicKey:   public,
		sign:        payment.Sign,
	}, nil
}

func deriveRole(account bip32.XPrv, role uint32) bip32.XPrv {
	parent := account.Derive(role)
	key := parent.Derive(0)
	clear(parent)
	return key
}

// Generate writes a mainnet enterprise key and its address once.
func Generate(w io.Writer) error {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return errors.New("Could not generate an Ed25519 signing key.")
	}
	key, err := bech32.EncodeFromBase256(normalKeyHRP, private[:ed25519.SeedSize])
	defer clear(private)
	if err != nil {
		return errors.New("Could not encode the generated signing key.")
	}
	address, err := encodeAddress(bip32.PublicKey(public).Hash(), nil)
	if err != nil {
		return err
	}
	output := "# Paste these two lines into the signer's env in your MCP client config. Keep the key private.\n" +
		"VECTOR_SIGNER_PRIVATE_KEY=" + key + "\n" +
		"VECTOR_SIGNER_ADDRESS=" + address + "\n\n" +
		"# Send this address (only this) to whoever funds your key: " + address + "\n"
	if n, err := io.WriteString(w, output); err != nil || n != len(output) {
		return errors.New("Could not write the generated signing key.")
	}
	return nil
}
