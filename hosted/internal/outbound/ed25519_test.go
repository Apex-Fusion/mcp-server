package outbound

import (
	"encoding/hex"
	"testing"
)

func TestLedgerSignature(t *testing.T) {
	decode := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// RFC 8032 section 7.1 test 1. The two scalar variants keep the curve
	// equation for the same public key and message but violate ledger rules.
	key := decode("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
	const ordinaryR = "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e06522490155"
	sig := decode(ordinaryR + "5fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b")
	identity := make([]byte, 32)
	identity[0], identity[31] = 1, 0x80
	basePointR := decode("58666666666666666666666666666666666666666666666666666666666666660100000000000000000000000000000000000000000000000000000000000000")
	for _, tc := range []struct {
		name          string
		key, sig, msg []byte
		want          bool
	}{
		{name: "valid", key: key, sig: sig, want: true},
		{name: "different message", key: key, sig: sig, msg: []byte("changed")},
		{name: "wrong key length", key: key[:31], sig: sig},
		{name: "wrong signature length", key: key, sig: sig[:63]},
		{name: "small-order key with sign bit", key: identity, sig: basePointR},
		{name: "small-order R with regular key", key: key, sig: decode("0100000000000000000000000000000000000000000000000000000000000000" + "756cf9b1d6f0d7a979b9d2af3dc2bc1294ec7cb6daa20eaff534c024fc57920f")},
		{name: "S plus group order", key: key, sig: decode(ordinaryR + "4c8c7872aa064e049dbb3013fbf29380d25bf5f0595bbe24655141438e7a101b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Verify(tc.key, tc.sig, tc.msg); got != tc.want {
				t.Fatalf("Verify = %t, want %t", got, tc.want)
			}
		})
	}
}
