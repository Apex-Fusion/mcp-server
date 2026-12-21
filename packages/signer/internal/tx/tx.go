package tx

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"golang.org/x/crypto/blake2b"
)

// Keep the local decode limit well above Vector's current ledger size limit.
const maxTransactionBytes = 256 << 10

var (
	errSize    = errors.New("The transaction is too large.")
	errBody    = errors.New("invalid transaction body")
	errWitness = errors.New("invalid transaction witness set")
	errAux     = errors.New("invalid transaction auxiliary data")
)

type Input struct {
	Hash  string
	Index uint64
}

type Output struct {
	Address  string
	Lovelace uint64
	Assets   int
}

type Withdrawal struct {
	KeyHash  string
	Lovelace uint64
}

type Refund struct {
	KeyHash  string
	Lovelace uint64
	Implicit bool // Legacy stake deregistration omits the refund amount.
}

type Transaction struct {
	Hash               [32]byte
	Fee                uint64
	Inputs, Collateral []Input
	Outputs            []Output
	CollateralReturn   *Output
	TotalCollateral    *uint64 // Nil if the body omits the field.
	Donation           uint64
	Deposits           big.Int // Explicit certificate and proposal deposits.
	UnknownDeposit     bool    // A legacy stake or pool registration may charge an implicit deposit.
	Withdrawals        []Withdrawal
	Refunds            []Refund
	WitnessKeys        []string
	Minted             int

	raw          []byte
	witnessStart int
	witnessMap   record
	vkeyField    span
	vkeys        []vkeyWitness
}

type vkeyWitness struct {
	publicKey [ed25519.PublicKeySize]byte
	raw       []byte
}

func Decode(cborHex string) (*Transaction, error) {
	tx, err := decode(cborHex)
	if err != nil {
		return nil, fmt.Errorf("Transaction could not be decoded: %w", err)
	}
	return tx, nil
}

func decode(cborHex string) (*Transaction, error) {
	if len(cborHex) > 2*maxTransactionBytes {
		return nil, errSize
	}
	raw, err := hex.DecodeString(cborHex)
	if err != nil {
		return nil, errors.New("The transaction is not even-length hex.")
	}
	c := cursor{raw: raw}
	top, ok := c.sequence(arrayMajor)
	if !ok || !top.indefinite && top.left != 4 {
		return nil, errCBOR
	}
	bodyStart := c.pos
	budget := len(raw)
	read := func(allowNull bool) ([]byte, error) {
		if !top.next(&c) {
			return nil, errCBOR
		}
		start := c.pos
		if err := c.walk(1, allowNull, &budget); err != nil {
			return nil, err
		}
		return raw[start:c.pos], nil
	}
	body, err := read(true) // Certificates and governance procedures have optional fields.
	if err != nil {
		return nil, err
	}
	witnessStart := c.pos
	witnesses, err := read(false)
	if err != nil {
		return nil, err
	}
	if !top.next(&c) || c.peek() != 0xf4 && c.peek() != 0xf5 {
		return nil, errors.New("invalid transaction is_valid flag")
	}
	c.pos++
	aux, err := read(c.peek() == 0xf6)
	if err != nil {
		return nil, err
	}
	itemsEnd := c.pos
	if top.next(&c) || c.pos != len(raw) {
		return nil, errTrailing
	}

	t := &Transaction{raw: raw[bodyStart:itemsEnd], witnessStart: witnessStart - bodyStart}
	if err := t.readBody(body); err != nil {
		return nil, err
	}
	if !t.readWitnesses(witnesses) {
		return nil, errWitness
	}
	if !isNull(aux) && !validAuxiliaryData(aux) {
		return nil, errAux
	}
	t.Hash = blake2b.Sum256(body)
	return t, nil
}

func (t *Transaction) readBody(raw []byte) error {
	var fields [23]span
	if _, ok := readRecord(raw, fields[:]); !ok || fields[6].end != 0 || fields[10].end != 0 || fields[12].end != 0 {
		return errBody
	}
	var ok bool
	if t.Inputs, ok = readInputs(fields[0].of(raw), true, true); !ok {
		return errors.New("invalid transaction inputs")
	}
	if t.Outputs, ok = readOutputs(fields[1].of(raw)); !ok {
		return errors.New("invalid transaction outputs")
	}
	if t.Fee, ok = unsigned(fields[2].of(raw)); !ok {
		return errors.New("invalid transaction fee")
	}
	for _, key := range [...]int{3, 8, 15, 21} {
		if fields[key].end != 0 {
			n, ok := unsigned(fields[key].of(raw))
			if !ok || key == 15 && n > 1 {
				return errBody
			}
		}
	}
	for _, key := range [...]int{7, 11} {
		if fields[key].end != 0 {
			if _, ok := bytesOf(fields[key].of(raw), 32); !ok {
				return errBody
			}
		}
	}
	if fields[4].end != 0 && !t.readCertificates(fields[4].of(raw)) {
		return errors.New("invalid transaction certificates")
	}
	if fields[5].end != 0 {
		if t.Withdrawals, ok = readWithdrawals(fields[5].of(raw), true); !ok || len(t.Withdrawals) == 0 {
			return errors.New("invalid transaction withdrawals")
		}
	}
	if fields[9].end != 0 {
		if t.Minted, ok = readAssets(fields[9].of(raw), true); !ok || t.Minted == 0 {
			return errors.New("invalid transaction mint")
		}
	}
	if fields[13].end != 0 {
		if t.Collateral, ok = readInputs(fields[13].of(raw), true, false); !ok {
			return errors.New("invalid transaction collateral inputs")
		}
	}
	if fields[14].end != 0 && !validKeyHashSet(fields[14].of(raw), false) {
		return errBody
	}
	if fields[16].end != 0 {
		o, ok := readOutput(fields[16].of(raw), 2)
		if !ok {
			return errors.New("invalid transaction collateral return")
		}
		t.CollateralReturn = &o
	}
	if fields[17].end != 0 {
		total, ok := unsigned(fields[17].of(raw))
		if !ok {
			return errBody
		}
		t.TotalCollateral = &total
	}
	if fields[18].end != 0 {
		if _, ok := readInputs(fields[18].of(raw), false, false); !ok {
			return errBody
		}
	}
	if fields[19].end != 0 && !validVotes(fields[19].of(raw)) ||
		fields[20].end != 0 && !t.readProposals(fields[20].of(raw)) {
		return errors.New("invalid transaction governance procedures")
	}
	if fields[22].end != 0 {
		if t.Donation, ok = unsigned(fields[22].of(raw)); !ok || t.Donation == 0 {
			return errBody
		}
	}
	return nil
}

func (t *Transaction) readWitnesses(raw []byte) bool {
	var fields [8]span
	r, ok := readRecord(raw, fields[:])
	if !ok {
		return false
	}
	t.witnessMap, t.vkeyField = r, fields[0]
	if fields[0].end != 0 {
		c := cursor{raw: fields[0].of(raw)}
		set, ok := c.set()
		if !ok || set.empty(&c) {
			return false
		}
		for set.next(&c) {
			start := c.pos
			pair, ok := c.sequence(arrayMajor)
			if !ok || !pair.next(&c) {
				return false
			}
			key, ok := c.byteString(ed25519.PublicKeySize)
			if !ok || len(key) != ed25519.PublicKeySize || !pair.next(&c) {
				return false
			}
			sig, ok := c.byteString(ed25519.SignatureSize)
			if !ok || len(sig) != ed25519.SignatureSize || pair.next(&c) {
				return false
			}
			t.vkeys = append(t.vkeys, vkeyWitness{publicKey: [ed25519.PublicKeySize]byte(key), raw: c.raw[start:c.pos]})
			t.WitnessKeys = append(t.WitnessKeys, common.Blake2b224Hash(key).String())
		}
		if c.pos != len(c.raw) {
			return false
		}
	}
	for kind := 1; kind < len(fields); kind++ {
		if fields[kind].end != 0 && !validWitnessField(kind, fields[kind].of(raw)) {
			return false
		}
	}
	return true
}

// WithWitness encodes a new Conway vkey set. Other witness entries and their
// order, the body, the validity flag and auxiliary data do not change.
func (t *Transaction) WithWitness(publicKey, signature []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return "", errors.New("invalid vkey witness length")
	}
	if t == nil || len(t.raw) == 0 {
		return "", errBody
	}
	own := [ed25519.PublicKeySize]byte(publicKey)
	count := len(t.vkeys) + 1
	for _, previous := range t.vkeys {
		if previous.publicKey == own {
			count--
		}
	}
	r := t.witnessMap
	out := make([]byte, 0, len(t.raw)+ed25519.PublicKeySize+ed25519.SignatureSize+12)
	out = append(out, 0x84) // Transaction.new writes a definite four-item envelope.
	var after int
	if t.vkeyField.end != 0 {
		out = append(out, t.raw[:t.witnessStart+t.vkeyField.start]...)
		after = t.witnessStart + t.vkeyField.end
	} else {
		// CML puts a newly added field 0 first. Do not sort the old
		// entries: their original relative order and encoding matter.
		after = t.witnessStart + r.headerEnd
		out = append(out, t.raw[:after]...)
		if !r.indefinite {
			if r.headerEnd == 1 {
				out[len(out)-1] = mapMajor<<5 | byte(r.count+1)
			} else {
				// At most eight fields; the count fits the original width.
				out[len(out)-1] = byte(r.count + 1)
			}
		}
		out = append(out, 0)
	}
	out = appendHead(out, tagMajor, setTag)
	out = appendHead(out, arrayMajor, uint64(count))
	placed := false
	for _, previous := range t.vkeys {
		if previous.publicKey != own {
			out = append(out, previous.raw...)
		} else if !placed {
			out = appendVkey(out, publicKey, signature)
			placed = true
		}
	}
	if !placed {
		out = appendVkey(out, publicKey, signature)
	}
	out = append(out, t.raw[after:]...)
	if len(out) > maxTransactionBytes {
		return "", errSize
	}
	return hex.EncodeToString(out), nil
}

func appendVkey(dst, publicKey, signature []byte) []byte {
	dst = append(dst, 0x82, 0x58, ed25519.PublicKeySize)
	dst = append(dst, publicKey...)
	dst = append(dst, 0x58, ed25519.SignatureSize)
	return append(dst, signature...)
}
