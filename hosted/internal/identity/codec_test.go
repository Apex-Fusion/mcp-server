package identity

import (
	"encoding/hex"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/blinklabs-io/plutigo/data"
)

// Aiken cbor.serialise vectors from packages/builder/test/fixtures/identity-cbor-fixtures.json.
const (
	fullGolden     = "d8799f582011111111111111111111111111111111111111111111111111111111111111119fd8799fd879805820222222222222222222222222222222222222222222222222222222222222222209d87a80ffd8799fd87a80582102333333333333333333333333333333333333333333333333333333333333333302d8799f584044444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444444ffffff9fd8799fd87980d8799f581c55555555555555555555555555555555555555555555555555555555ffd8799f536469643a7765623a6578616d706c652e6f7267ff1b000001a1998e4400d8799f1b000001a8f665cc00ff03d8799f1b000001a2340d0c00ffffd8799fd87a80d87b80d87a801b000001a1998e4400d87a8001d87a80ffd8799fd87980d87a9f581c66666666666666666666666666666666666666666666666666666666ffd87a801b000001a1998e4400d87a8003d87a80ffff01d8799fd8799f582077777777777777777777777777777777777777777777777777777777777777771b000001a1c2c12400ffffd87a9f582088888888888888888888888888888888888888888888888888888888888888880201ff004d666978747572652d6167656e745f584046697874757265206167656e7420666f7220636f646563207061726974792074657374732e20497473206465736372697074696f6e206973206c6f6e67657220567468616e2073697874792d666f75722062797465732eff55766563746f722d6167656e742d74656d706c617465409f4e6f63722e657874726163742e7631546c6c6d2e746578742e67656e65726174652e7631ff1b000001a1998e4400d87a9f9fd8799fd87b80061b000001a19eb4a0001b000001a1c2c12400ffd8799fd87a9f581c66666666666666666666666666666666666666666666666666666666ff18401b000001a1a3dafc001b000001a23e59c400ffffffff"
	retiredGolden  = "d8799f58201212121212121212121212121212121212121212121212121212121212121212808000d87a80d87980004d726574697265642d6167656e74404040801b000001a1998e4400d87c9f1b000001a2008d7400d87a80ffff"
	revokedGolden  = "d8799f58201111111111111111111111111111111111111111111111111111111111111111808000d87a80d87980034d7265766f6b65642d6167656e74404040801b000001a1998e4400d87b9fd87b80011b000001a1cd0ddc00d8799f1b000001a1c7e78000ffd8799f58209999999999999999999999999999999999999999999999999999999999999999ffffff"
	legacyGolden   = "d8799fd8799f581caaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaff4c4c6567616379204167656e74582041207265636f7264206f6620746865206c65676163792072656769737472792e9f53646f63756d656e742d65787472616374696f6eff46637573746f6d582068747470733a2f2f6c65676163792e6578616d706c652e6f72672f6167656e741b00000198d9c19800ff"
	fixtureCreated = 1_793_577_600_000
)

func textHex(s string) string { return hex.EncodeToString([]byte(s)) }

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func goldenRecord(t *testing.T, s string) Record {
	t.Helper()
	r, err := Decode(unhex(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestIdentityDatumGolden(t *testing.T) {
	controller := Signer{Type: "ControllerSet"}
	m1 := Signer{Type: "Script", Hash: strings.Repeat("66", 28)}
	for _, tc := range []struct {
		name, cbor string
		want       Record
	}{
		{"suspended", fullGolden, Record{
			Controller: strings.Repeat("11", 32),
			Keys: []Key{
				{KeyType: "Ed25519", Key: strings.Repeat("22", 32), Purposes: 9},
				{KeyType: "P256", Key: "02" + strings.Repeat("33", 32), Purposes: 2, Pop: new(strings.Repeat("44", 64))},
			},
			Parties: []Party{
				{Role: "Accountable", Signer: Signer{Type: "KeyHash", Hash: strings.Repeat("55", 28)},
					Organisation: new(textHex("did:web:example.org")), NotBefore: fixtureCreated,
					NotAfter: new(int64(1_825_200_000_000)), Rights: 3, RemovalAfter: new(int64(1_796_169_600_000))},
				{Role: "Responsible", Signer: controller, NotBefore: fixtureCreated, Rights: 1},
				{Role: "Accountable", Signer: m1, NotBefore: fixtureCreated, Rights: 3},
			},
			GuardianThreshold: 1,
			PendingRecovery:   &PendingRecovery{NewController: strings.Repeat("77", 32), EffectiveAfter: 1_794_268_800_000},
			Lineage:           Lineage{Type: "Subagent", Parent: strings.Repeat("88", 32), ParentEpoch: 2, Depth: 1},
			Name:              textHex("fixture-agent"), Description: textHex("Fixture agent for codec parity tests. Its description is longer than sixty-four bytes."),
			Framework: textHex("vector-agent-template"), Capabilities: []string{textHex("ocr.extract.v1"), textHex("llm.text.generate.v1")},
			CreatedAt: fixtureCreated, Status: Status{Type: "Suspended", Holds: []Hold{
				{By: controller, Reason: 6, Since: 1_793_664_000_000, Until: 1_794_268_800_000},
				{By: m1, Reason: 64, Since: 1_793_750_400_000, Until: 1_796_342_400_000},
			}},
		}},
		{"revoked", revokedGolden, Record{
			Controller: strings.Repeat("11", 32), Keys: []Key{}, Parties: []Party{}, Lineage: Lineage{Type: "Root"}, SubagentEpoch: 3,
			Name: textHex("revoked-agent"), Capabilities: []string{}, CreatedAt: fixtureCreated,
			Status: Status{Type: "Revoked", By: controller, Reason: 1, At: 1_794_441_600_000,
				InvalidFrom: new(int64(1_794_355_200_000)), Successor: strings.Repeat("99", 32)},
		}},
		{"retired", retiredGolden, Record{
			Controller: strings.Repeat("12", 32), Keys: []Key{}, Parties: []Party{}, Lineage: Lineage{Type: "Root"},
			Name: textHex("retired-agent"), Capabilities: []string{}, CreatedAt: fixtureCreated,
			Status: Status{Type: "Retired", At: 1_795_305_600_000},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goldenRecord(t, tc.cbor); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded record = %+v, want %+v", got, tc.want)
			}
			raw, err := Encode(tc.want)
			if err != nil || hex.EncodeToString(raw) != tc.cbor {
				t.Fatalf("encode got %x, %v; want %s", raw, err, tc.cbor)
			}
		})
	}
}

func TestIdentityDatumStrictShape(t *testing.T) {
	raw := unhex(t, fullGolden)
	d, err := p.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := p.Fields(d, 0, 14)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field   int
		replace p.Data
		want    string
	}{
		{0, p.Bytes("ab"), "record.controller: expected 32 bytes"},
		{4, p.Constr(0), "record.pending_recovery: expected 1 fields"},
		{6, p.Int(-1), "record.subagent_epoch: integer -1 outside"},
		{6, p.Int(1 << 53), "record.subagent_epoch: integer outside the safe range"},
		{12, p.Int(MaxTimeMS + 1), "record.created_at: integer 253402300800000 outside"},
		{13, p.Constr(4), "record.status: unknown constructor 4"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			changed := slices.Clone(f)
			changed[tc.field] = tc.replace
			encoded, err := p.Encode(p.Constr(0, changed...))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(encoded); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decode error = %v; want %q", err, tc.want)
			}
		})
	}
	if _, err := Decode(append(raw, 0)); err == nil || !strings.Contains(err.Error(), "cbor: not Plutus Data") {
		t.Fatalf("trailing byte was not refused: %v", err)
	}
	r := goldenRecord(t, fullGolden)
	r.Name = "fffe00" // Not UTF-8. Updates must not change these bytes.
	r.Status = Status{Type: "Active"}
	encoded, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := goldenRecord(t, hex.EncodeToString(encoded)); got.Name != r.Name || got.Status.Type != "Active" {
		t.Fatalf("changed preserved bytes or status: name=%s, status=%s", got.Name, got.Status.Type)
	}
}

func TestLegacyDatumGoldenAndTimestamp(t *testing.T) {
	raw := unhex(t, legacyGolden)
	r, err := DecodeLegacy(raw)
	want := LegacyRecord{
		Owner: Signer{Type: "VerificationKey", Hash: strings.Repeat("aa", 28)}, Name: textHex("Legacy Agent"),
		Description: textHex("A record of the legacy registry."), Capabilities: []string{textHex("document-extraction")},
		Framework: textHex("custom"), Endpoint: textHex("https://legacy.example.org/agent"),
	}
	if err != nil || !reflect.DeepEqual(r, want) {
		t.Fatalf("legacy decode = %+v, %v; want %+v", r, err, want)
	}
	d, err := p.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := p.Fields(d, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	limit := new(big.Int).Lsh(big.NewInt(1), 64)
	for _, tc := range []struct {
		time  *big.Int
		valid bool
	}{
		{limit, true}, {new(big.Int).Neg(limit), true}, {new(big.Int).Add(limit, big.NewInt(1)), false},
	} {
		f[6] = data.NewInteger(tc.time)
		cb, err := p.Encode(p.Constr(0, f...))
		if err != nil {
			t.Fatal(err)
		}
		_, err = DecodeLegacy(cb)
		if tc.valid && err != nil || !tc.valid && (err == nil || !strings.Contains(err.Error(), "legacy.registered_at: integer")) {
			t.Fatalf("decode legacy registered_at = %s: %v (valid = %t)", tc.time, err, tc.valid)
		}
	}
}
