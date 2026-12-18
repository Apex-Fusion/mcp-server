package attestation

import (
	"encoding/hex"
	"errors"
	"math/big"

	"github.com/fxamacker/cbor/v2"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
)

const saltedDigestRule = "Types principal_binding (4) and approval (5) need a salted digest: SHA-256(salt ++ document). The salt stays off-chain with the document, so the owner can delete both."

var envelopeCBOR = func() cbor.EncMode {
	m, err := cbor.CoreDetEncOptions().EncMode()
	if err != nil {
		panic(err)
	}
	return m
}()

// didKey renders the Ed25519 multicodec (0xed 0x01) and key as base58btc.
func didKey(key string) string {
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	var publicKey [34]byte
	publicKey[0], publicKey[1] = 0xed, 0x01
	_, _ = hex.Decode(publicKey[2:], []byte(key)) // The datum codec checks the key.
	var n, rem big.Int
	n.SetBytes(publicKey[:])
	base := big.NewInt(58)
	var out [47]byte // A 34-byte unsigned value needs at most 47 base58 digits.
	i := len(out)
	for n.Sign() > 0 {
		n.QuoRem(&n, base, &rem)
		i--
		out[i] = alphabet[rem.Int64()]
	}
	return "did:key:z" + string(out[i:])
}

func did(id string) string { return "did:vector:" + id }

// sigStructure is the COSE Hash Envelope signature input of Part 2 Section 4.2.
// Core deterministic encoding sorts by the bytes of the encoded CBOR keys.
func sigStructure(a datum) ([]byte, error) {
	var issuer, kid string
	if a.IssuerID == "" {
		issuer = didKey(a.Issuer)
		kid = issuer + "#" + issuer[len("did:key:"):]
	} else {
		issuer = did(a.IssuerID)
		kid = issuer + "#" + identity.KeyHash(a.Issuer)
	}
	digest, err := hex.DecodeString(a.Digest)
	if err != nil || len(digest) != 32 {
		return nil, errors.New("digest must be 32 bytes (the SHA-256 of the document)")
	}
	protected := map[int]any{
		1: -19, // Ed25519
		4: []byte(kid),
		15: map[int]any{
			1: issuer,
			2: did(a.Subject),
			6: a.IssuedAt / 1000,
		},
		258: -16, // SHA-256
	}
	if a.Format != nil {
		protected[259] = *a.Format
	}
	header, err := envelopeCBOR.Marshal(protected)
	if err != nil {
		return nil, err
	}
	return envelopeCBOR.Marshal([]any{"Signature1", header, []byte{}, digest})
}

func envelopeVerifies(a datum, message []byte) bool {
	var key [32]byte
	var signature [64]byte
	if !fixedHex(a.Issuer, key[:]) || !fixedHex(a.EnvelopeSig, signature[:]) {
		return false
	}
	return outbound.Verify(key[:], signature[:], message)
}

func fixedHex(s string, dst []byte) bool {
	if len(s) != 2*len(dst) {
		return false
	}
	_, err := hex.Decode(dst, []byte(s))
	return err == nil
}
