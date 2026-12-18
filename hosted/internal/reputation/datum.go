package reputation

import (
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	reputationPolicy  = "fad945ab20f61a58fbdf6a33a8f491899b7dd4167fb64200bc060424"
	reputationAddress = "addr1w8adj3dtyrmp5k8mma4r8285jxyeklw5zelmvssqhsrqgfqc9uavs"
	seedStakeID       = "0000000000000000000000000000000000000000000000000000000000000000#0"
	maxSafeInteger    = 1<<53 - 1
)

var policyHash = func() (hash common.Blake2b224) {
	if err := hash.UnmarshalText([]byte(reputationPolicy)); err != nil {
		panic(err)
	}
	return hash
}()

// stakeDatum is the eight-field identity-era datum. The opening output uses
// the same layout but has no stake token and carries a placeholder stake ID.
type stakeDatum struct {
	agent, owner, stakeID string
	amount, updated       int64
	capabilities, locks   []string
	history               *data.Integer
}

func (d stakeDatum) value() (p.Data, error) {
	hash, index, _ := strings.Cut(d.stakeID, "#")
	n, err := strconv.ParseInt(index, 10, 64)
	if err != nil || n < 0 || n > maxSafeInteger || !lowerHex(hash, 32) {
		return nil, errors.New("stake datum: stake_id is not an output reference")
	}
	var history p.Data
	if d.history != nil {
		history = d.history
	} else {
		history = p.Int(0)
	}
	return p.Constr(0,
		p.Bytes(d.agent), p.Constr(0, p.Bytes(d.owner)), p.Int(d.amount), listData(d.capabilities),
		p.Int(d.updated), history, listData(d.locks), p.Constr(0, p.Bytes(hash), p.Int(n)),
	), nil
}

func decodeStakeDatum(raw []byte) (stakeDatum, error) {
	d, err := p.Decode(raw)
	if err != nil {
		return stakeDatum{}, errors.New("not a stake datum (not Plutus data)")
	}
	return stakeDatumOf(d)
}

func stakeDatumOf(v p.Data) (d stakeDatum, err error) {
	fields, err := p.Fields(v, 0, 8)
	if err != nil {
		return d, errors.New("not a stake datum (expected constructor 0 with 8 fields)")
	}
	if d.agent, err = p.Hex(fields[0], 32); err != nil {
		return d, errors.New("stake datum: agent_did is not 32 bytes")
	}
	owner, err := p.Fields(fields[1], 0, 1)
	if err == nil {
		d.owner, err = p.Hex(owner[0], 28)
	}
	if err != nil {
		return d, errors.New("stake datum: owner is not a verification-key credential")
	}
	amount, amountOK := fields[2].(*data.Integer)
	updated, updatedOK := fields[4].(*data.Integer)
	history, historyOK := fields[5].(*data.Integer)
	if !amountOK || !updatedOK || !historyOK {
		return d, errors.New("stake datum: an integer field is not an integer")
	}
	if !amount.Inner.IsInt64() {
		return d, errors.New("stake datum: stake_amount is out of range")
	}
	if !updated.Inner.IsInt64() || updated.Inner.Sign() < 0 || updated.Inner.Int64() > maxSafeInteger {
		return d, errors.New("stake datum: last_updated is not a time")
	}
	d.amount, d.updated, d.history = amount.Inner.Int64(), updated.Inner.Int64(), history
	if d.capabilities, err = hexList(fields[3]); err != nil {
		return d, errors.New("stake datum: staked_capabilities is not a list of bytes")
	}
	if d.locks, err = hexList(fields[6]); err != nil {
		return d, errors.New("stake datum: challenge_locks is not a list of bytes")
	}
	ref, err := p.Fields(fields[7], 0, 2)
	if err != nil {
		return d, errors.New("stake datum: stake_id is not an output reference")
	}
	hash, hashErr := p.Hex(ref[0], 32)
	index, indexErr := p.Number(ref[1])
	if hashErr != nil || indexErr != nil || index < 0 || index > maxSafeInteger {
		return d, errors.New("stake datum: stake_id is not an output reference")
	}
	d.stakeID = hash + "#" + strconv.FormatInt(index, 10)
	return d, nil
}

func lowerHex(s string, size int) bool {
	if len(s) != size*2 {
		return false
	}
	for i := range len(s) {
		if b := s[i]; (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

func hexList(v p.Data) ([]string, error) {
	fields, err := p.Items(v)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(fields))
	for i, item := range fields {
		out[i], err = p.Hex(item, -1)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func listData(values []string) p.Data {
	items := make([]p.Data, len(values))
	for i, value := range values {
		items[i] = p.Bytes(value)
	}
	return p.List(items...)
}

func tokenName(agent string) []byte {
	id, _ := hex.DecodeString(agent) // All callers use an already validated identifier.
	digest := common.Blake2b256Hash(id)
	var name [32]byte
	copy(name[:], "rstk_")
	copy(name[5:], digest[:27])
	return name[:]
}

func capabilityText(encoded string) string {
	b, _ := hex.DecodeString(encoded)
	if !utf8.Valid(b) {
		return "0x" + encoded
	}
	return strings.TrimPrefix(string(b), "\ufeff")
}

func capabilitiesText(capabilities []string) []string {
	out := make([]string, len(capabilities))
	for i, c := range capabilities {
		out[i] = capabilityText(c)
	}
	return out
}
