package outbound

import "crypto/ed25519"

// Verify checks an Ed25519 signature by the ledger rules. Go checks the curve
// equation and requires S below the group order. The ledger also refuses a
// small-order public key or R point, including non-canonical spellings.
func Verify(key, signature, message []byte) bool {
	if len(key) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return false
	}
	return !smallOrder(key) && !smallOrder(signature[:ed25519.PublicKeySize]) && ed25519.Verify(key, message, signature)
}

// The y coordinates of the points of order 1, 2, 4 and 8, plus the alternate
// encodings of 0 and 1. Ignore the x sign bit when comparing encodings.
var smallOrderPoints = [...][ed25519.PublicKeySize]byte{
	{},
	{1},
	{
		0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0, 0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0,
		0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39, 0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x05,
	},
	{
		0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f,
		0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a,
	},
	nearModulus(0xec),
	nearModulus(0xed),
	nearModulus(0xee),
}

func nearModulus(first byte) [ed25519.PublicKeySize]byte {
	var y [ed25519.PublicKeySize]byte
	y[0], y[31] = first, 0x7f
	for i := 1; i < 31; i++ {
		y[i] = 0xff
	}
	return y
}

func smallOrder(p []byte) bool {
	y := [ed25519.PublicKeySize]byte(p)
	y[31] &= 0x7f
	for _, point := range smallOrderPoints {
		if y == point {
			return true
		}
	}
	return false
}
