package attestation

import (
	"encoding/hex"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
)

func TestAttestationDatumWire(t *testing.T) {
	// The Aiken CBOR fixture attestation_datum_full, including the 64-byte
	// chunks of the locator, both links, and the nested contest anchor.
	golden := "d8799f5820" + strings.Repeat("a1", 32) + "5820" + strings.Repeat("a2", 32) +
		"d8799f5820" + strings.Repeat("a3", 32) + "ff02d8799f1832ffd8799f5820" + strings.Repeat("a4", 32) +
		"ff5820" + strings.Repeat("a5", 32) +
		"d8799f5f584068747470733a2f2f6174746573746174696f6e732e6578616d706c652e6f72672f766563746f722f323032362f31312f30322f666978747572652d6174746573" +
		"54746174696f6e2d646f63756d656e742e6a736f6effffd8799f5840" + strings.Repeat("a6", 64) +
		"ff1b000001a1998e4400d8799f1b000001a1998e4400ffd8799f1b000001a8f665cc00ffd87a80d87a9f1b000001a2340d0c0005ff" +
		"d8799fd8799f582668747470733a2f2f7375626a6563742e6578616d706c652e6f72672f7265706c792e6a736f6e5820" + strings.Repeat("a7", 32) +
		"ffff9fd8799f005820" + strings.Repeat("a8", 32) + "ffd8799f035820" + strings.Repeat("a9", 32) + "ffffff"
	want := datum{
		Subject: strings.Repeat("a1", 32), Issuer: strings.Repeat("a2", 32), IssuerID: strings.Repeat("a3", 32),
		Type: 2, Format: new(int64(50)), Profile: strings.Repeat("a4", 32), Digest: strings.Repeat("a5", 32), EnvelopeSig: strings.Repeat("a6", 64),
		Locator:  new(hex.EncodeToString([]byte("https://attestations.example.org/vector/2026/11/02/fixture-attestation-document.json"))),
		IssuedAt: 1793577600000, ValidFrom: new(int64(1793577600000)), ValidUntil: new(int64(1825200000000)), Solicited: true,
		Revoked:   &revocation{At: 1796169600000, Reason: big.NewInt(5)},
		Contested: &anchor{hex.EncodeToString([]byte("https://subject.example.org/reply.json")), strings.Repeat("a7", 32)},
		Links:     []link{{0, strings.Repeat("a8", 32)}, {3, strings.Repeat("a9", 32)}},
	}
	raw, err := hex.DecodeString(golden)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeDatum(raw, false)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("decode Aiken fixture: %+v, %v", got, err)
	}
	encoded, err := ledgerData(datumData(want))
	if err != nil || hex.EncodeToString(encoded.Cbor()) != golden {
		t.Fatalf("encode Aiken fixture: %x, %v", encoded.Cbor(), err)
	}

	// The same datum, with a reason outside both the JS and int64 ranges.
	// The read must keep its decimal text and cannot change the other fields.
	reason := new(big.Int).Lsh(big.NewInt(1), 70)
	wide := strings.Replace(golden, "d87a9f1b000001a2340d0c0005ff", "d87a9f1b000001a2340d0c00c249400000000000000000ff", 1)
	rawWide, err := hex.DecodeString(wide)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDatum(rawWide, false); err == nil || !strings.Contains(err.Error(), "attestation.status.reason") {
		t.Fatalf("builder should refuse the wide reason, got %v", err)
	}
	got, err = decodeDatum(rawWide, true)
	want.Revoked.Reason = reason
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read should keep the wide reason: %+v, %v", got, err)
	}
	if info := attestationJSON(view{a: got}, got.IssuedAt); info.RevokeReason != "1180591620717411303424" {
		t.Fatalf("wide revocation reason in JSON: %#v", info.RevokeReason)
	}
}

func TestAttestationRedeemerWire(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		encode     func() (common.Datum, error)
	}{
		{"attest", "d8799fd8799f5820" + strings.Repeat("f4", 32) + "00ffff", func() (common.Datum, error) { return attestRedeemer(strings.Repeat("f4", 32) + "#0") }},
		{"revoke", "d8799f05ff", func() (common.Datum, error) { return revokeRedeemer(5) }},
		{"contest", "d87a80", contestRedeemer},
		{"withdraw", "d87b80", withdrawRedeemer},
		{"burn", "d87a80", burnRedeemer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.encode()
			if err != nil || hex.EncodeToString(got.Cbor()) != tc.want {
				t.Fatalf("%x, %v; want %s", got.Cbor(), err, tc.want)
			}
		})
	}
}

const (
	registeredKey   = "48075a597e721a156e2e0799de5cc0c5324dc6e7eaf1cdd46250868ec53215dd"
	unregisteredKey = "5e212c0980e4b39fc09721134aa02109374edfd260c0d3d03cb501c8d65457a9"
)

func TestEnvelopeWire(t *testing.T) {
	// OpenSSL signatures from attestation-build.test.ts, not signed by this codec.
	for _, tc := range []struct {
		name string
		a    datum
	}{
		{"registered", datum{
			Issuer: registeredKey, IssuerID: strings.Repeat("5c", 32), Subject: strings.Repeat("7a", 32),
			IssuedAt: 1_795_000_000_000, Format: new(int64(50)), Digest: strings.Repeat("3e", 32),
			EnvelopeSig: "1eaaf285ca048878e99b29fdbd7c5e7bef255616c22c434789bbbf69a8bd0bc1e8c329eee5d440d54eaa69f015f8e14afe138c711a39ab54d269a170be089107",
		}},
		{"unregistered", datum{
			Issuer: unregisteredKey, Subject: strings.Repeat("7b", 32), IssuedAt: 1_795_000_060_000,
			Digest: strings.Repeat("4f", 32), EnvelopeSig: "11377c3e22ac7a958bc84a01aa7bb5b360baf7dc541a50882cf7da1278674810cefb480fe792690b4ee1c38ec8cc320c2bb2ee037d45f821a63e195022f9050d",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := sigStructure(tc.a)
			if err != nil || !envelopeVerifies(tc.a, msg) {
				t.Fatalf("golden envelope does not verify: %x, %v", msg, err)
			}
			changed := tc.a
			changed.Format = new(int64(51))
			msg, err = sigStructure(changed)
			if err != nil || envelopeVerifies(changed, msg) {
				t.Fatalf("a change to the signed format must not verify: %v", err)
			}
		})
	}
}

func TestIssuerAuthorityUsesAssertionPurpose(t *testing.T) {
	a := datum{Issuer: registeredKey, IssuerID: strings.Repeat("5c", 32)}
	for _, tc := range []struct {
		name, by, key, refusal string
		purposes               int64
	}{
		{name: "listed", key: registeredKey, purposes: identity.PurposeAssertion},
		{name: "authentication only", key: unregisteredKey, purposes: identity.PurposeAuthentication},
		{name: "issuer without assertion", by: "issuer", refusal: "no longer listed with the assertion purpose", purposes: identity.PurposeAuthentication},
		{name: "controller chosen", by: "controller", key: unregisteredKey, purposes: identity.PurposeAssertion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &identity.Entry{ID: a.IssuerID, Record: identity.Record{Controller: unregisteredKey,
				Keys: []identity.Key{{KeyType: "Ed25519", Key: a.Issuer, Purposes: tc.purposes}}}}
			got, err := chooseAuthority(a, tc.by, issuer)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("want %q, got %v", tc.refusal, err)
				}
				return
			}
			if err != nil || len(got.signers) != 1 || got.signers[0].KeyHash != identity.KeyHash(tc.key) {
				t.Fatalf("wrong signer: %+v, %v", got.signers, err)
			}
		})
	}
}
