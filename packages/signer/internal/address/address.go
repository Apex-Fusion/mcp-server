package address

import (
	"encoding/hex"

	"github.com/btcsuite/btcd/btcutil/bech32"
)

// PaymentKeyHash validates a CIP-19 payment address. A script address is valid
// but has no payment key hash, even when its stake credential is a key.
func PaymentKeyHash(address string) (string, bool) {
	const (
		hashLen       = 28
		enterpriseLen = 1 + hashLen
		baseLen       = 1 + 2*hashLen
		maxTextLen    = len("addr_test") + 1 + (baseLen*8+4)/5 + 6
	)
	if len(address) > maxTextLen {
		return "", false
	}
	hrp, words, version, err := bech32.DecodeNoLimitWithVersion(address)
	if err != nil || version != bech32.Version0 {
		return "", false
	}
	payload, err := bech32.ConvertBits(words, 5, 8, false)
	if err != nil || len(payload) < enterpriseLen {
		return "", false
	}
	switch payload[0] & 0x0f {
	case 0:
		if hrp != "addr_test" {
			return "", false
		}
	case 1:
		if hrp != "addr" {
			return "", false
		}
	default:
		return "", false
	}

	kind := payload[0] >> 4
	switch kind {
	case 0, 1, 2, 3: // Base.
		if len(payload) != baseLen {
			return "", false
		}
	case 4, 5: // Pointer.
		if !validPointer(payload[enterpriseLen:]) {
			return "", false
		}
	case 6, 7: // Enterprise.
		if len(payload) != enterpriseLen {
			return "", false
		}
	default:
		return "", false
	}
	if kind&1 != 0 {
		return "", true
	}
	return hex.EncodeToString(payload[1:enterpriseLen]), true
}

func validPointer(raw []byte) bool {
	// Slot number (32 bits), transaction index and certificate index (16 bits each).
	for _, bits := range [...]uint{32, 16, 16} {
		if len(raw) == 0 || raw[0] == 0x80 { // no leading zero groups
			return false
		}
		var n uint64
		for groups := (bits + 6) / 7; ; groups-- {
			if groups == 0 || len(raw) == 0 {
				return false
			}
			b := raw[0]
			raw = raw[1:]
			n = n<<7 | uint64(b&0x7f)
			if b&0x80 == 0 {
				break
			}
		}
		if n>>bits != 0 {
			return false
		}
	}
	return len(raw) == 0
}
