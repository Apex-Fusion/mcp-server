package cosign

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

type testKey struct {
	priv   ed25519.PrivateKey
	public []byte
	hash   common.Blake2b224
}

func key(n byte) testKey {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
	pub := []byte(priv.Public().(ed25519.PublicKey))
	return testKey{priv, pub, common.Blake2b224Hash(pub)}
}

func testCBOR(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := cbor.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func vkey(t *testing.T, k testKey, body []byte) []byte {
	t.Helper()
	h := common.Blake2b256Hash(body)
	return testCBOR(t, []any{k.public, ed25519.Sign(k.priv, h[:])})
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func witnessSet(t *testing.T, vkeys ...[]byte) []byte {
	t.Helper()
	list := make([]cbor.RawMessage, len(vkeys))
	for i, v := range vkeys {
		list[i] = v
	}
	return testCBOR(t, map[uint64]any{0: list})
}

func transaction(body, set []byte) []byte { return join([]byte{0x84}, body, set, []byte{0xf5, 0xf6}) }

func hexText(text string) string { return hex.EncodeToString([]byte(text)) }

func address(t *testing.T, typ uint8, hash common.Blake2b224) common.Address {
	t.Helper()
	a, err := common.NewAddressFromParts(typ, common.AddressNetworkMainnet, hash[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

type fixture struct {
	zero, at                           time.Time
	principal, delegate, wallet, other testKey
	d                                  deployment.Deployment
	delegationID, delegateID           string
	record                             identity.Record
	body                               []byte
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	f := fixture{zero: time.Date(2026, time.November, 14, 0, 0, 0, 0, time.UTC), principal: key(1), delegate: key(2), wallet: key(3), other: key(4)}
	f.at = f.zero.Add(24 * time.Hour)
	policy := common.Blake2b224Hash([]byte("delegation"))
	identityPolicy := common.Blake2b224Hash([]byte("identity"))
	addr := address(t, common.AddressTypeScriptNone, policy)
	f.d = deployment.Deployment{DelegationHash: policy.String(), DelegationAddress: addr.String(), IdentityHash: identityPolicy.String(), IdentityAddress: address(t, common.AddressTypeScriptNone, identityPolicy).String()}
	f.delegationID, f.delegateID = strings.Repeat("11", 32), strings.Repeat("22", 32)
	f.record = identity.Record{
		Controller: hex.EncodeToString(f.other.public),
		Keys:       []identity.Key{{KeyType: "Ed25519", Key: hex.EncodeToString(f.delegate.public), Purposes: identity.PurposeDelegation}},
		Parties:    []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}, NotBefore: f.zero.UnixMilli(), Rights: 3}},
		Lineage:    identity.Lineage{Type: "Root"}, Name: hexText("Delegate"), Endpoint: hexText("https://Bücher.example:0443/prior/path?a=b#c"),
		CreatedAt: f.zero.UnixMilli(), Status: identity.Status{Type: "Active"},
	}
	plutus := p.Constr(0,
		p.Constr(0, p.Bytes(f.principal.hash.String()), p.Option(nil)), p.Option(nil),
		p.Bytes(f.delegateID), p.Bytes(f.delegate.hash.String()),
		p.List(p.Bytes(hexText("marketplace.hire.v1"))), p.List(),
		p.Int(f.zero.UnixMilli()), p.Int(f.at.Add(24*time.Hour).UnixMilli()), p.Int(1), p.Int(0), p.Option(nil),
		p.Option(p.Constr(0, p.Int(7_000_000), p.Int(7_000_000), p.Int(86_400_000))),
	)
	datum, err := p.Encode(plutus)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := hex.DecodeString(f.delegationID)
	assets := map[cbor.ByteString]map[cbor.ByteString]uint64{cbor.NewByteString(policy[:]): {cbor.NewByteString(id): 1}}
	input := func(n byte) []any { return []any{bytes.Repeat([]byte{n}, 32), uint64(0)} }
	fields := map[uint64]any{
		0:  [][]any{input(0xaa)},
		1:  []any{map[uint64]any{0: addr, 1: []any{uint64(2_000_000), assets}, 2: []any{uint64(1), cbor.Tag{Number: 24, Content: datum}}}},
		2:  uint64(200_000),
		3:  uint64(86_400 + 1800),
		8:  uint64(86_400 - 60),
		9:  assets,
		13: [][]any{input(0xbb)},
		14: [][]byte{f.principal.hash[:], f.delegate.hash[:]},
		18: [][]any{input(0xcc)},
	}
	canonical := testCBOR(t, fields)
	f.body = join([]byte{0xb8, byte(len(fields))}, canonical[1:]) // A wider definite-length header.
	return f
}

type roundTrip func(*http.Request) (*http.Response, error)

func (rt roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func jsonBytes(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f fixture) service(t *testing.T, record identity.Record, omit string, send sendRequest) (*service, *int) {
	t.Helper()
	rawRecord, err := identity.Encode(record)
	if err != nil {
		t.Fatal(err)
	}
	reads := new(int)
	wallet := address(t, common.AddressTypeKeyNone, f.wallet.hash).String()
	other := address(t, common.AddressTypeKeyNone, f.other.hash).String()
	client := &provider.Client{KoiosURL: "https://index.example", OgmiosURL: "https://node.example", HTTP: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		*reads++
		respond := func(v any) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(jsonBytes(t, v)))}, nil
		}
		if req.URL.Host == "index.example" && req.URL.Path == "/api/v1/asset_utxos" {
			return respond([]any{})
		}
		var call struct {
			Method string `json:"method"`
			Params struct {
				Addresses []string `json:"addresses"`
				Refs      []struct {
					Tx struct {
						ID string `json:"id"`
					} `json:"transaction"`
					Index uint32 `json:"index"`
				} `json:"outputReferences"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		switch call.Method {
		case "queryNetwork/startTime":
			return respond(map[string]any{"result": f.zero.Format(time.RFC3339Nano)})
		case "queryLedgerState/utxo":
			rows := []map[string]any{}
			row := func(id, addr string, index uint32, tokens map[string]any) map[string]any {
				return map[string]any{"transaction": map[string]string{"id": id}, "index": index, "address": addr, "value": tokens}
			}
			if slices.Equal(call.Params.Addresses, []string{f.d.IdentityAddress}) {
				r := row(strings.Repeat("dd", 32), f.d.IdentityAddress, 0, map[string]any{"ada": map[string]int{"lovelace": 2_000_000}, f.d.IdentityHash: map[string]int{f.delegateID: 1}})
				r["datum"] = hex.EncodeToString(rawRecord)
				rows = append(rows, r)
			}
			for _, ref := range call.Params.Refs {
				if ref.Tx.ID == omit {
					continue
				}
				addr := wallet
				switch ref.Tx.ID {
				case strings.Repeat("cc", 32):
					addr = other // A reference input's key is not a signer.
				case strings.Repeat("aa", 32), strings.Repeat("bb", 32):
				default:
					t.Fatalf("unexpected input query: %s", ref.Tx.ID)
				}
				rows = append(rows, row(ref.Tx.ID, addr, ref.Index, map[string]any{"ada": map[string]int{"lovelace": 10_000_000}}))
			}
			return respond(map[string]any{"result": rows})
		default:
			t.Fatalf("unexpected node or index request: %s %s", req.URL, call.Method)
			return nil, fmt.Errorf("unexpected request")
		}
	})}}
	return &service{node: client, deployment: &f.d, send: send, now: func() time.Time { return f.at }, limiter: newOriginLimiter()}, reads
}

func TestCosignKeepsCallerBytes(t *testing.T) {
	f := newFixture(t)
	principal := vkey(t, f.principal, f.body)
	// The caller uses an indefinite witness array and a non-minimal map key.
	principal = join([]byte{0x9f}, principal[1:], []byte{0xff})
	other := vkey(t, f.other, f.body)
	delegate := vkey(t, f.delegate, f.body)
	prefix := []byte{0xbf, 0x18, 0x00}
	// Keep an untagged list of Plutus datums and an unrelated witness field.
	fields := []byte{0x04, 0x81, 0xd8, 0x79, 0x80, 0x06, 0x81, 0x42, 0x41, 0x01, 0xff}
	aux := []byte{0xa1, 0x18, 0x01, 0x61, 'a'}
	sent := join([]byte{0x9f}, f.body, prefix, []byte{0x9f}, other, principal, []byte{0xff}, fields, []byte{0xf5}, aux, []byte{0xff})
	want := join([]byte{0x9f}, f.body, prefix, []byte{0xd9, 0x01, 0x02, 0x83}, other, principal, delegate, fields, []byte{0xf5}, aux, []byte{0xff})
	// The agent drops all caller witnesses, changes the validity flag, and
	// encodes its own witness differently. Only its key and signature survive.
	answer := join([]byte{0x84}, f.body, witnessSet(t, join([]byte{0x9f}, delegate[1:], []byte{0xff})), []byte{0xf4, 0xf6})
	calls := 0
	s, _ := f.service(t, f.record, "", func(_ context.Context, method, url string, h http.Header, body []byte, cap int64, timeout time.Duration) (int, []byte, error) {
		calls++
		wantBody := `{"transaction":"` + hex.EncodeToString(sent) + `"}`
		if method != "POST" || url != "https://xn--bcher-kva.example/cosign/delegate" || string(body) != wantBody || cap != 65_536 || timeout != 30*time.Second {
			t.Fatalf("unexpected signing request: %s %s; correct body = %t, cap = %d, timeout = %s", method, url, string(body) == wantBody, cap, timeout)
		}
		if len(h) != 3 || h.Get("Accept") != "application/json" || h.Get("Content-Type") != "application/json" || h.Get("User-Agent") != "vector-mcp-builder/"+server.Version {
			t.Fatalf("unexpected signing request headers: %v", h)
		}
		return 200, jsonBytes(t, map[string]string{"transaction": strings.ToUpper(hex.EncodeToString(answer))}), nil
	})
	input := jsonBytes(t, map[string]string{"txCbor": strings.ToUpper(hex.EncodeToString(sent)), "endpoint": "https://not-the-agent.example"})
	got, err := s.handle(t.Context(), input)
	if err != nil || calls != 1 {
		t.Fatalf("calls = %d, err = %v; %s", calls, err, got)
	}
	if !strings.Contains(got, "**Co-signed TX CBOR:**\n```\n"+hex.EncodeToString(want)+"\n```") {
		t.Fatalf("the result did not preserve the caller's CBOR: %s", got)
	}
	_, block, _ := strings.Cut(got, "\n```json\n")
	block, _, _ = strings.Cut(block, "\n```")
	var summary struct {
		Hash    string   `json:"tx_hash"`
		Origin  string   `json:"agent_origin"`
		Signed  []string `json:"signed_by"`
		Missing []struct {
			Key   string   `json:"key_hash"`
			Roles []string `json:"roles"`
		} `json:"missing_signers"`
		All bool `json:"all_signers_present"`
	}
	if err := json.Unmarshal([]byte(block), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Hash != common.Blake2b256Hash(f.body).String() || summary.Origin != "https://xn--bcher-kva.example" ||
		!slices.Equal(summary.Signed, []string{f.other.hash.String(), f.principal.hash.String(), f.delegate.hash.String()}) ||
		summary.All || len(summary.Missing) != 1 || summary.Missing[0].Key != f.wallet.hash.String() || !slices.Equal(summary.Missing[0].Roles, []string{"wallet (inputs, fee and collateral)"}) {
		t.Fatalf("incorrect signer or transaction summary: %+v", summary)
	}
}

func withBodyField(t *testing.T, body []byte, field uint64, value any) []byte {
	t.Helper()
	var fields map[uint64]cbor.RawMessage
	if _, err := cbor.Decode(body, &fields); err != nil {
		t.Fatal(err)
	}
	fields[field] = testCBOR(t, value)
	return testCBOR(t, fields)
}

func TestCosignRefusesBeforeSending(t *testing.T) {
	f := newFixture(t)
	principal, delegate := vkey(t, f.principal, f.body), vkey(t, f.delegate, f.body)
	valid := transaction(f.body, witnessSet(t, principal))
	unsigned := transaction(f.body, []byte{0xa0})
	withWithdrawal := join([]byte{0xbf}, f.body[2:], []byte{0x18, 0x05, 0xa0, 0xff})
	// A vote with no anchor uses null inside the forbidden field.
	withVote := join([]byte{0xbf}, f.body[2:], []byte{0x13, 0xa1, 0x82, 0x00, 0x58, 0x1c}, bytes.Repeat([]byte{0x01}, 28), []byte{0xa1, 0x82, 0x58, 0x20}, bytes.Repeat([]byte{0x02}, 32), []byte{0x00, 0x82, 0x01, 0xf6, 0xff})
	omitsPrincipal := withBodyField(t, f.body, 14, [][]byte{f.delegate.hash[:]})
	expired := withBodyField(t, f.body, 3, uint64(86_400))
	wrongBody := append(bytes.Clone(f.body), 0)
	suspended := f.record
	suspended.Status = identity.Status{Type: "Suspended", Holds: []identity.Hold{{By: identity.Signer{Type: "ControllerSet"}, Reason: 6, Since: f.zero.UnixMilli(), Until: f.at.Add(time.Minute).UnixMilli()}}}
	noKey := f.record
	noKey.Keys = []identity.Key{{KeyType: "Ed25519", Key: hex.EncodeToString(f.delegate.public), Purposes: identity.PurposeTransaction}}
	credentials := f.record
	credentials.Endpoint = hexText("https://user:not-for-display@agent.example/secret")
	for _, tc := range []struct {
		name, want string
		tx         []byte
		record     identity.Record
		omit       string
		local      bool
	}{
		{"unsigned", "has no vkey witness", unsigned, f.record, "", true},
		{"duplicate principal", "has 2 vkey witnesses", transaction(f.body, witnessSet(t, principal, principal)), f.record, "", true},
		{"missing principal that the body omits", "principal key (delegator), has no vkey witness", transaction(omitsPrincipal, witnessSet(t, vkey(t, f.other, omitsPrincipal))), f.record, "", true},
		{"invalid principal signature", "whose signature does not verify", transaction(f.body, witnessSet(t, vkey(t, f.principal, wrongBody))), f.record, "", true},
		{"already signed", "already carries a signature of the delegate key", transaction(f.body, witnessSet(t, principal, delegate)), f.record, "", true},
		{"empty withdrawal field", "it has a withdrawals field", transaction(withWithdrawal, witnessSet(t, principal)), f.record, "", true},
		{"vote with a null anchor", "it has a voting procedures field", transaction(withVote, witnessSet(t, principal)), f.record, "", true},
		{"trailing CBOR", "does not decode as a transaction", join(valid, []byte{0}), f.record, "", true},
		{"deep auxiliary data", "does not decode as a transaction", join(valid[:len(valid)-1], bytes.Repeat([]byte{0x81}, 64), []byte{0}), f.record, "", true},
		{"end of window", "validity window of the transaction ended", transaction(expired, witnessSet(t, vkey(t, f.principal, expired))), f.record, "", false},
		{"wrong purpose", "does not list the delegate key", valid, noKey, "", false},
		{"hold overlaps the window", "is Suspended over the validity window", valid, suspended, "", false},
		{"record URL has credentials", "carries a user name or password", valid, credentials, "", false},
		{"no confirmed collateral", "The node does not have 1 of the 3 outputs", valid, f.record, strings.Repeat("bb", 32), false},
		{"no confirmed reference", "The node does not have 1 of the 3 outputs", valid, f.record, strings.Repeat("cc", 32), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reads := f.service(t, tc.record, tc.omit, func(context.Context, string, string, http.Header, []byte, int64, time.Duration) (int, []byte, error) {
				t.Fatal("refused request reached the agent")
				return 0, nil, nil
			})
			got, err := s.request(t.Context(), hex.EncodeToString(tc.tx), "caller")
			if err != nil || !strings.Contains(got, tc.want) || !strings.Contains(got, "Nothing was sent.") || strings.Contains(got, "not-for-display") {
				t.Fatalf("want refusal %q, got %q (%v)", tc.want, got, err)
			}
			if tc.local && *reads != 0 {
				t.Fatalf("refused transaction read the node %d times", *reads)
			}
		})
	}
}

func TestCosignRefusesUntrustedAnswer(t *testing.T) {
	f := newFixture(t)
	sent := hex.EncodeToString(transaction(f.body, witnessSet(t, vkey(t, f.principal, f.body))))
	delegate := vkey(t, f.delegate, f.body)
	changed := join([]byte{0xbf}, f.body[2:], []byte{0xff}) // Same fields, different bytes.
	answer := func(body, set []byte) []byte {
		return jsonBytes(t, map[string]string{"transaction": hex.EncodeToString(transaction(body, set)), "message": "not-for-display"})
	}
	for _, tc := range []struct {
		name, want string
		status     int
		reply      []byte
		err        error
	}{
		{"changed body encoding", "its body is not the body that was sent", 200, answer(changed, witnessSet(t, vkey(t, f.delegate, changed))), nil},
		{"duplicate delegate witness", "it has 2 vkey witnesses of the delegate key", 200, answer(f.body, witnessSet(t, delegate, delegate)), nil},
		{"no delegate witness", "no vkey witness of the delegate key", 200, answer(f.body, witnessSet(t, vkey(t, f.other, f.body))), nil},
		{"wrong delegate signature", "signature of the delegate key does not verify", 200, answer(f.body, witnessSet(t, vkey(t, f.delegate, changed))), nil},
		{"known refusal", "refused the transaction with principal_not_allowed (HTTP 403)", 403, []byte(`{"error":"principal_not_allowed","message":"not-for-display"}`), nil},
		{"unknown refusal", "refused the transaction (HTTP 429)", 429, []byte(`{"error":"not-for-display"}`), nil},
		{"redirect", "The host received the transaction.", 0, nil, fmt.Errorf("%w: not-for-display", outbound.ErrRedirect)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s, _ := f.service(t, f.record, "", func(context.Context, string, string, http.Header, []byte, int64, time.Duration) (int, []byte, error) {
				calls++
				return tc.status, tc.reply, tc.err
			})
			got, err := s.request(t.Context(), sent, "caller")
			if calls != 1 || err != nil || !strings.Contains(got, tc.want) || strings.Contains(got, "not-for-display") || strings.Contains(got, "Co-signed TX CBOR") {
				t.Fatalf("want refusal %q, got %q (%v) after %d calls", tc.want, got, err, calls)
			}
		})
	}
}

func TestOriginQuotaUsesBothSlidingWindows(t *testing.T) {
	l := newOriginLimiter()
	at := time.Unix(100, 0)
	now := func() time.Time { return at }
	const one, two = "https://one.example", "https://two.example"
	for i := range 10 {
		for range 3 {
			if wait, _ := l.check(one, fmt.Sprint(i), now); wait != 0 {
				t.Fatalf("caller %d incorrectly refused for %d ms", i, wait)
			}
		}
		if wait, caller := l.check(one, fmt.Sprint(i), now); wait != 60_000 || !caller {
			t.Fatalf("fourth request should hit the caller quota: %d, %t", wait, caller)
		}
	}
	if wait, caller := l.check(one, "new", now); wait != 60_000 || caller {
		t.Fatalf("the origin cannot send request 31: %d, %t", wait, caller)
	}
	if wait, _ := l.check(two, "0", now); wait != 0 {
		t.Fatalf("requests to another origin should not count: %d", wait)
	}
	at = at.Add(59*time.Second + 999*time.Millisecond)
	if wait, _ := l.check(one, "new", now); wait != 1 {
		t.Fatalf("quota reset too early: %d", wait)
	}
	at = at.Add(time.Millisecond)
	for range 3 {
		if wait, _ := l.check(one, "new", now); wait != 0 {
			t.Fatalf("refused requests consumed a caller quota or the window did not reset: %d", wait)
		}
	}
}
