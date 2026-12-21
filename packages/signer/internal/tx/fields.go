package tx

import (
	"encoding/hex"
	"math"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/btcsuite/btcd/btcutil/bech32"
)

func readInputs(raw []byte, retain, allowEmpty bool) ([]Input, bool) {
	type inputRef struct {
		hash  [32]byte
		index uint64
	}
	c := cursor{raw: raw}
	set, ok := c.set()
	if !ok || !allowEmpty && set.empty(&c) {
		return nil, false
	}
	var out []Input
	seen := make(map[inputRef]struct{})
	for set.next(&c) {
		pair, ok := c.sequence(arrayMajor)
		if !ok || !pair.next(&c) {
			return nil, false
		}
		hash, ok := c.byteString(32)
		if !ok || len(hash) != 32 || !pair.next(&c) {
			return nil, false
		}
		index, ok := c.unsigned()
		if !ok || index > math.MaxUint16 || pair.next(&c) || !addUnique(seen, inputRef{[32]byte(hash), index}) {
			return nil, false
		}
		if retain {
			out = append(out, Input{Hash: hex.EncodeToString(hash), Index: index})
		}
	}
	return out, c.pos == len(raw)
}

func readOutputs(raw []byte) ([]Output, bool) {
	c := cursor{raw: raw}
	items, ok := c.sequence(arrayMajor)
	if !ok {
		return nil, false
	}
	var out []Output
	for items.next(&c) {
		o, ok := readOutput(c.item(), 3) // transaction array, body map, output list
		if !ok {
			return nil, false
		}
		out = append(out, o)
	}
	return out, c.pos == len(raw)
}

func readOutput(raw []byte, depth int) (Output, bool) {
	if len(raw) == 0 {
		return Output{}, false
	}
	var address, amount []byte
	if raw[0]>>5 == arrayMajor {
		var fields [3][]byte
		n, ok := tuple(raw, fields[:])
		if !ok || n < 2 {
			return Output{}, false
		}
		if n == 3 {
			if _, ok := bytesOf(fields[2], 32); !ok {
				return Output{}, false
			}
		}
		address, amount = fields[0], fields[1]
	} else {
		var fields [4]span
		if _, ok := readRecord(raw, fields[:]); !ok {
			return Output{}, false
		}
		if fields[2].end != 0 && !validDatumOption(fields[2].of(raw)) ||
			fields[3].end != 0 && !validScriptRef(fields[3].of(raw)) {
			return Output{}, false
		}
		address, amount = fields[0].of(raw), fields[1].of(raw)
	}
	addr, ok := readAddress(address, depth+1)
	if !ok || len(amount) == 0 {
		return Output{}, false
	}
	var assets int
	if amount[0]>>5 == arrayMajor {
		var value [2][]byte
		n, ok := tuple(amount, value[:])
		if !ok || n != 2 {
			return Output{}, false
		}
		if assets, ok = readAssets(value[1], false); !ok {
			return Output{}, false
		}
		amount = value[0]
	}
	coin, ok := unsigned(amount)
	return Output{Address: addr, Lovelace: coin, Assets: assets}, ok
}

func readAddress(raw []byte, depth int) (string, bool) {
	c := cursor{raw: raw}
	b, ok := c.byteString(len(raw))
	if !ok || len(b) == 0 || c.pos != len(raw) {
		return "", false
	}
	if b[0]>>4 == common.AddressTypeByron {
		// A Byron address holds CBOR in the address bytes, not in a tag in the
		// transaction itself. Apply the same exact scan before the library.
		inner := cursor{raw: b}
		budget := len(b)
		if inner.walk(depth, false, &budget) != nil || inner.pos != len(b) {
			return "", false
		}
	}
	addr, err := common.NewAddressFromBytes(b)
	if err != nil || addr.Type() == common.AddressTypeNoneKey || addr.Type() == common.AddressTypeNoneScript ||
		common.CheckAddressPointerInRange(addr) != nil {
		return "", false
	}
	// CML renders even Byron outputs in Bech32. Use the exact checked address
	// bytes; do not normalize the address by re-encoding the library value.
	prefix := "addr"
	if addr.NetworkId() != common.AddressNetworkMainnet {
		prefix = "addr_test"
	}
	words, err := bech32.ConvertBits(b, 8, 5, true)
	if err != nil {
		return "", false
	}
	text, err := bech32.Encode(prefix, words)
	return text, err == nil
}

func readAssets(raw []byte, mint bool) (int, bool) {
	c := cursor{raw: raw}
	policies, ok := c.sequence(mapMajor)
	if !ok {
		return 0, false
	}
	seenPolicies := make(map[[28]byte]struct{})
	var count int
	for policies.next(&c) {
		hash, ok := c.byteString(28)
		if !ok || len(hash) != 28 || !addUnique(seenPolicies, [28]byte(hash)) {
			return 0, false
		}
		names, ok := c.sequence(mapMajor)
		if !ok {
			return 0, false
		}
		before := count
		seenNames := make(map[[33]byte]struct{})
		for names.next(&c) {
			name, ok := c.byteString(32)
			if !ok {
				return 0, false
			}
			key := [33]byte{byte(len(name))}
			copy(key[1:], name)
			if !addUnique(seenNames, key) {
				return 0, false
			}
			h, ok := c.head()
			if !ok || !(h.major == uintMajor && h.arg != 0 || mint && h.major == negativeMajor) ||
				mint && h.arg > math.MaxInt64 {
				return 0, false
			}
			count++
		}
		if count == before {
			return 0, false // a policy must name at least one asset
		}
	}
	return count, c.pos == len(raw)
}

func readWithdrawals(raw []byte, retain bool) ([]Withdrawal, bool) {
	c := cursor{raw: raw}
	accounts, ok := c.sequence(mapMajor)
	if !ok {
		return nil, false
	}
	var out []Withdrawal
	seen := make(map[[29]byte]struct{})
	for accounts.next(&c) {
		account, ok := c.byteString(29)
		if !ok || !isRewardAccount(account) || !addUnique(seen, [29]byte(account)) {
			return nil, false
		}
		amount, ok := c.unsigned()
		if !ok {
			return nil, false
		}
		if retain {
			w := Withdrawal{Lovelace: amount}
			if account[0]>>4 == common.AddressTypeNoneKey {
				w.KeyHash = hex.EncodeToString(account[1:])
			}
			out = append(out, w)
		}
	}
	return out, c.pos == len(raw)
}

func isRewardAccount(account []byte) bool {
	return len(account) == 29 && account[0]&15 <= 1 &&
		(account[0]>>4 == common.AddressTypeNoneKey || account[0]>>4 == common.AddressTypeNoneScript)
}

func validKeyHashSet(raw []byte, allowEmpty bool) bool {
	c := cursor{raw: raw}
	set, ok := c.set()
	if !ok || !allowEmpty && set.empty(&c) {
		return false
	}
	seen := make(map[[28]byte]struct{})
	for set.next(&c) {
		key, ok := c.byteString(28)
		if !ok || len(key) != 28 || !addUnique(seen, [28]byte(key)) {
			return false
		}
	}
	return c.pos == len(raw)
}

func addUnique[K comparable](seen map[K]struct{}, key K) bool {
	if _, duplicate := seen[key]; duplicate {
		return false
	}
	seen[key] = struct{}{}
	return true
}
