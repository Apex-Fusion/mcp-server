// Package plutus maps Vector wire values to the constructor layout used by Aiken.
package plutus

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
	"github.com/fxamacker/cbor/v2"
)

type Data = data.PlutusData

func Constr(index uint, fields ...Data) Data { return data.NewConstr(uint64(index), fields...) }
func List(fields ...Data) Data               { return data.NewList(fields...) }
func Int(n int64) Data                       { return data.NewInteger(big.NewInt(n)) }
func Bool(v bool) Data {
	if v {
		return Constr(1)
	}
	return Constr(0)
}
func Option(v Data) Data {
	if v == nil {
		return Constr(1)
	}
	return Constr(0, v)
}

// Bytes is for validated hex fields. Never encode a partial value on invalid hex.
func Bytes(s string) Data {
	v, err := hex.DecodeString(s)
	if err != nil {
		return nil
	}
	return &data.ByteString{Inner: v}
}

func Encode(d Data) ([]byte, error) {
	if d == nil {
		return nil, errors.New("missing Plutus data")
	}
	return data.Encode(d)
}

var mode = func() cbor.DecMode {
	m, err := (cbor.DecOptions{MaxNestedLevels: 64}).DecMode()
	if err != nil {
		panic(err)
	}
	return m
}()

func Decode(raw []byte) (Data, error) {
	if err := mode.Wellformed(raw); err != nil {
		return nil, err
	}
	return data.Decode(raw)
}
func Tag(d Data) (uint, []Data, error) {
	c, ok := d.(*data.Constr)
	if !ok || c.Tag == nil || !c.Tag.IsUint64() {
		return 0, nil, errors.New("expected a constructor")
	}
	return uint(c.Tag.Uint64()), c.Fields, nil
}
func Fields(d Data, index uint, count int) ([]Data, error) {
	tag, fs, err := Tag(d)
	if err != nil {
		return nil, err
	}
	if tag != index || len(fs) != count {
		return nil, fmt.Errorf("expected constructor %d with %d fields, got %d with %d", index, count, tag, len(fs))
	}
	return fs, nil
}
func Items(d Data) ([]Data, error) {
	l, ok := d.(*data.List)
	if !ok {
		return nil, errors.New("expected a list")
	}
	return l.Items, nil
}
func Unwrap(d Data) (Data, error) {
	tag, fs, err := Tag(d)
	if err != nil {
		return nil, err
	}
	if tag == 1 && len(fs) == 0 {
		return nil, nil
	}
	if tag == 0 && len(fs) == 1 {
		return fs[0], nil
	}
	return nil, errors.New("expected Some or None")
}
func Hex(d Data, size int) (string, error) {
	b, ok := d.(*data.ByteString)
	if !ok {
		return "", errors.New("expected bytes")
	}
	if size >= 0 && len(b.Inner) != size {
		return "", fmt.Errorf("expected %d bytes, got %d", size, len(b.Inner))
	}
	return hex.EncodeToString(b.Inner), nil
}
func Number(d Data) (int64, error) {
	n, ok := d.(*data.Integer)
	if !ok || n.Inner == nil || !n.Inner.IsInt64() {
		return 0, errors.New("expected a 64-bit integer")
	}
	return n.Inner.Int64(), nil
}
func OutRef(ref string) (Data, error) {
	hash, index, ok := strings.Cut(ref, "#")
	n, err := strconv.ParseUint(index, 10, 32)
	if !ok || err != nil || len(hash) != 64 || strconv.FormatUint(n, 10) != index {
		return nil, fmt.Errorf("expected a transaction hash and output index")
	}
	b := Bytes(hash)
	if b == nil {
		return nil, errors.New("invalid transaction hash")
	}
	return Constr(0, b, Int(int64(n))), nil
}
func RefOf(d Data) (string, error) {
	fs, err := Fields(d, 0, 2)
	if err != nil {
		return "", err
	}
	h, err := Hex(fs[0], 32)
	if err != nil {
		return "", err
	}
	idx, err := Number(fs[1])
	if err != nil || idx < 0 || idx > 1<<32-1 {
		return "", errors.New("invalid output index")
	}
	return h + "#" + strconv.FormatInt(idx, 10), nil
}
func Address(s string) (Data, error) {
	if len(s) > 1024 {
		return nil, errors.New("address: text exceeds 1024 characters")
	}
	a, err := common.NewAddress(s)
	if err != nil {
		return nil, errors.New("address: not a valid address")
	}
	t := a.Type()
	if t > 3 && t != 6 && t != 7 {
		return nil, errors.New("address: expected a base or enterprise address")
	}
	payment := Constr(uint(t&1), Bytes(a.PaymentKeyHash().String()))
	var stake Data
	if t < 4 {
		stake = Constr(0, Constr(uint(t>>1), Bytes(a.StakeKeyHash().String())))
	}
	return Constr(0, payment, Option(stake)), nil
}
func credential(d Data) (uint8, []byte, error) {
	t, f, err := Tag(d)
	if err != nil || t > 1 || len(f) != 1 {
		return 0, nil, errors.New("invalid address credential")
	}
	b, ok := f[0].(*data.ByteString)
	if !ok || len(b.Inner) != 28 {
		return 0, nil, errors.New("invalid credential hash")
	}
	return uint8(t), b.Inner, nil
}
func Bech32(d Data) (string, error) {
	f, err := Fields(d, 0, 2)
	if err != nil {
		return "", err
	}
	kind, payment, err := credential(f[0])
	if err != nil {
		return "", err
	}
	stake, err := Unwrap(f[1])
	if err != nil {
		return "", err
	}
	var stakeHash []byte
	if stake == nil {
		kind += 6
	} else {
		inline, err := Fields(stake, 0, 1)
		if err != nil {
			return "", errors.New("unsupported pointer address or invalid staking credential")
		}
		sk, sh, err := credential(inline[0])
		if err != nil {
			return "", err
		}
		kind += sk << 1
		stakeHash = sh
	}
	a, err := common.NewAddressFromParts(kind, common.AddressNetworkMainnet, payment, stakeHash)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}
