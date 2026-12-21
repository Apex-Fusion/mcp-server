package wallet

import (
	"errors"

	"github.com/btcsuite/btcd/btcutil/bech32"
)

const (
	credentialSize     = 28
	paymentAddressSize = 1 + credentialSize
	baseAddressSize    = paymentAddressSize + credentialSize
	mainnetTag         = 1
)

func encodeAddress(payment, stake []byte) (string, error) {
	// CIP-19 type 0 has two key credentials. Type 6 is enterprise.
	var data [baseAddressSize]byte
	copy(data[1:paymentAddressSize], payment)
	size := paymentAddressSize
	data[0] = 0x60 | mainnetTag
	if stake != nil {
		data[0] = mainnetTag
		copy(data[paymentAddressSize:], stake)
		size = baseAddressSize
	}
	address, err := bech32.EncodeFromBase256("addr", data[:size])
	if err != nil {
		return "", errors.New("Could not encode the signer address.")
	}
	return address, nil
}

// Cardano Bech32 accepts strings over 90 characters, but not Bech32m.
func decodeBech32(text string) (string, []byte) {
	hrp, words, version, err := bech32.DecodeNoLimitWithVersion(text)
	defer clear(words)
	if err != nil || version != bech32.Version0 {
		return "", nil
	}
	data, err := bech32.ConvertBits(words, 5, 8, false)
	if err != nil {
		return "", nil
	}
	return hrp, data
}
