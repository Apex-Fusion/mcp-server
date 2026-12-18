package marketplace

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/fxamacker/cbor/v2"
)

const (
	fixturePostTx        = "1f1566b4fb32fe5af98a686d97383db7cd02bd47eae7f2742187d67e335c8538"
	fixtureLegacyAddress = "addr1wxqsaczee4upnn50n9dwgw9mkph77yqp0d9p0y5ul9c6jysrv9dl5"
	fixtureBuyerHash     = "60e82034791d90a7e80130423f5c08061211339b86128a4fda158dc9"
	fixtureSupplierHash  = "401af418a7e6fb106277292881fcdeaa1cc15b5b112e9c8bdb2d46c9"
	fixtureSubmittedAt   = 1786530034711
	fixtureEscrowValue   = 2261030
)

func TestResolveLegacyEscrowChain(t *testing.T) {
	open := escrowPublicHex(t, "marketplace.fixture.ts", "ESCROW_OPEN_DATUM_HEX")
	submitted := escrowFixtureDatum(t, open, escrowSubmitted, nil, nil)
	claim := strings.Repeat("c1", 32)
	submit := strings.Repeat("ee", 32)
	decoy := strings.Repeat("de", 32)
	staked := escrowFixtureAddress(t, common.AddressTypeScriptKey, legacyEscrowHash, fixtureBuyerHash)
	// The decoy comes from the Claim transaction's change, not its script
	// output. Even an identical credential hash does not make a key a script.
	change := escrowFixtureAddress(t, common.AddressTypeKeyNone, legacyEscrowHash, "")
	for _, tc := range []struct {
		name, wantError string
		omitClaim       bool
		onlyDecoy       bool
		invalidSubmit   bool
		ambiguous       bool
		rootValue       string
		nodeAmount      int64
	}{
		{name: "valid stake variant", nodeAmount: fixtureEscrowValue},
		{name: "no script input", onlyDecoy: true, wantError: "descends from escrow"},
		{name: "missing Claim", omitClaim: true, wantError: "does not know the transaction"},
		{name: "failed Submit", invalidSubmit: true, wantError: "None of"},
		{name: "ambiguous spends", ambiguous: true, wantError: "More than one UTxO descends"},
		{name: "underfunded Post", rootValue: "2199999", wantError: "datum owes 2200000 lovelace"},
		{name: "node value disagreement", nodeAmount: fixtureEscrowValue - 1, wantError: "Koios and the node disagree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := escrowFixtureWorld{
				root: escrowFixtureRow(fixturePostTx, fixtureLegacyAddress, open, true),
				candidates: []map[string]any{
					escrowFixtureRow(decoy, fixtureLegacyAddress, submitted, false),
				},
				node: []map[string]any{escrowFixtureNode(submit, staked, submitted, tc.nodeAmount)},
				txs: map[string]any{
					submit: escrowFixtureTx(submit, claim, 0, fixtureLegacyAddress, legacyEscrowHash),
					decoy:  escrowFixtureTx(decoy, claim, 1, change, legacyEscrowHash),
				},
			}
			if !tc.onlyDecoy {
				w.candidates = append(w.candidates, escrowFixtureRow(submit, staked, submitted, false))
			}
			if !tc.omitClaim {
				w.txs[claim] = escrowFixtureTx(claim, fixturePostTx, 0, fixtureLegacyAddress, legacyEscrowHash)
			}
			if tc.invalidSubmit {
				w.txs[submit].(map[string]any)["valid_contract"] = false
			}
			if tc.ambiguous {
				w.txs[decoy] = escrowFixtureTx(decoy, claim, 0, fixtureLegacyAddress, legacyEscrowHash)
			}
			if tc.rootValue != "" {
				w.root["value"] = tc.rootValue
			}
			e, err := Resolve(t.Context(), w.client(), nil, "\ufeff "+strings.ToUpper(fixturePostTx)+"#00 \ufeff")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Resolve error = %v; want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.Ref != fixturePostTx+"#0" || e.Live.Id.Id().String() != submit || e.Live.Output.Address().String() != staked {
				t.Fatalf("Resolved %s at %s, %s", e.Ref, e.Live.Id, e.Live.Output.Address())
			}
			if e.Identity || e.State != "Submitted" || !e.HasSubmittedAt || e.SubmittedAt != fixtureSubmittedAt ||
				e.Buyer != fixtureBuyerHash || e.Supplier != fixtureSupplierHash || e.Price != 200_000 || e.BuyerBond != 1_000_000 || e.SupplierBond != 1_000_000 {
				t.Fatalf("Incorrect escrow terms: %+v", e)
			}
		})
	}
}

func TestResolveEscrowNodeFailure(t *testing.T) {
	open := escrowPublicHex(t, "marketplace.fixture.ts", "ESCROW_OPEN_DATUM_HEX")
	world := escrowFixtureWorld{root: escrowFixtureRow(fixturePostTx, fixtureLegacyAddress, open, false)}
	c := world.client()
	c.HTTP.Transport = escrowFixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/node" {
			body := `{"error":{"code":-32603,"message":"internal error: request data echoed here"}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return world.reply(req)
	})
	const ref = fixturePostTx + "#0"
	_, err := Resolve(t.Context(), c, nil, ref)
	const want = "Could not read escrow " + ref + " from the node: Ogmios request failed (queryLedgerState/utxo): -32603"
	if err == nil || err.Error() != want {
		t.Fatalf("Resolve error = %v; want %q", err, want)
	}
}

func TestResolveIdentityRefund(t *testing.T) {
	open := escrowPublicHex(t, "marketplace.fixture.ts", "ESCROW_OPEN_DATUM_HEX")
	// The published escrow credential in ledger-read-mainnet.json. These
	// tests use only its address. The escrow datum is a variant of the TS fixture.
	const identityHash = "bdd86d9ac1e6f2ef6bcf81c14522f86ada1b438ca7ae0c90c8459deb"
	const identityAddr = "addr1wx7asmv6c8n09mmte7quz3fzlp4d5x6r3jn6urysepzem6cdcfuk3"
	d := &deployment.Deployment{EscrowHash: identityHash, EscrowAddress: identityAddr}
	agentID := bytes.Repeat([]byte{0xae}, 32)
	payment, _ := hex.DecodeString(fixtureSupplierHash)
	stake, _ := hex.DecodeString(fixtureBuyerHash)
	base := escrowFixtureConstr(0, escrowFixtureConstr(1, payment), escrowFixtureConstr(0, escrowFixtureConstr(0, escrowFixtureConstr(0, stake))))
	pointer := escrowFixtureConstr(0, escrowFixtureConstr(1, payment), escrowFixtureConstr(0, escrowFixtureConstr(1, 10, 1, 0)))
	wide := cbor.RawMessage{0x1b, 0, 0, 0, 0, 0, 0, 0, 1}
	refund := func(addr cbor.Tag, value any) cbor.Tag {
		return escrowFixtureConstr(0, escrowFixtureConstr(0, addr, escrowFixtureConstr(0, value)))
	}
	post := strings.Repeat("e1", 32)
	claim := strings.Repeat("e2", 32)
	for _, tc := range []struct {
		name, wantError  string
		address          string
		root, live, node cbor.Tag
	}{
		{name: "original inline bytes", address: identityAddr, root: refund(base, 1), live: refund(base, 1), node: refund(base, wide)},
		{name: "changed refund", address: identityAddr, root: refund(base, 1), live: refund(base, 2), node: refund(base, 2), wantError: "in refund, which Claim"},
		{name: "staked continuation", address: escrowFixtureAddress(t, common.AddressTypeScriptKey, identityHash, fixtureBuyerHash), root: refund(base, 1), live: refund(base, 1), node: refund(base, 1), wantError: "No live continuation"},
		{name: "pointer refund", address: identityAddr, root: refund(pointer, 1), live: refund(pointer, 1), node: refund(pointer, 1), wantError: "refunds to a pointer address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootDatum := escrowFixtureDatum(t, open, escrowOpen, agentID, tc.root)
			liveDatum := escrowFixtureDatum(t, open, escrowClaimed, agentID, tc.live)
			nodeDatum := escrowFixtureDatum(t, open, escrowClaimed, agentID, tc.node)
			w := escrowFixtureWorld{
				root:       escrowFixtureRow(post, identityAddr, rootDatum, true),
				candidates: []map[string]any{escrowFixtureRow(claim, tc.address, liveDatum, false)},
				node:       []map[string]any{escrowFixtureNode(claim, tc.address, nodeDatum, fixtureEscrowValue)},
				txs:        map[string]any{claim: escrowFixtureTx(claim, post, 0, identityAddr, identityHash)},
			}
			e, err := Resolve(t.Context(), w.client(), d, post+"#0")
			if err == nil {
				// Only actions that actually pay the refund need its address.
				_, err = escrowBuyerPayout(&e, common.Address{}, e.BuyerBond, minPayment)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Resolve error = %v; want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			receiver, err := common.NewAddress(e.RefundAddress)
			if err != nil {
				t.Fatal(err)
			}
			// CIP-19 type 1 is script payment and key stake; network 1 is mainnet.
			want := bytes.Join([][]byte{{0x11}, payment, stake}, nil)
			got, err := receiver.Bytes()
			if err != nil || !bytes.Equal(got, want) || !bytes.Equal(e.RefundDatum, wide) || !e.Identity || e.AgentID != hex.EncodeToString(agentID) {
				t.Fatalf("Incorrect identity refund: address %x, datum %x, agent %q, error %v", got, e.RefundDatum, e.AgentID, err)
			}
		})
	}
}

func TestEscrowReferenceRejectsWrongScript(t *testing.T) {
	legacy := escrowPublicHex(t, "escrow-script.fixture.ts", "ESCROW_SCRIPT_CBOR")
	other := bytes.Clone(legacy)
	other[len(other)-1] ^= 1
	ref, _ := parseEscrowRef(legacyEscrowReference)
	for _, tc := range []struct {
		name, lang, wantError string
		script                []byte
	}{
		{name: "published script", lang: "plutus:v3", script: legacy},
		{name: "different hash", lang: "plutus:v3", script: other, wantError: "holds script"},
		{name: "different version", lang: "plutus:v2", script: legacy, wantError: "not a Plutus V3 script"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := escrowFixtureNode(ref.hash, fixtureLegacyAddress, nil, 7_000_000)
			node["script"] = map[string]any{"language": tc.lang, "cbor": hex.EncodeToString(tc.script)}
			w := escrowFixtureWorld{node: []map[string]any{node}}
			u, err := Reference(t.Context(), w.client(), nil, false)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Reference error = %v; want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || u.Id.Id().String() != ref.hash || u.Id.Index() != ref.index {
				t.Fatalf("Incorrect reference %v: %v", u.Id, err)
			}
		})
	}
}

func escrowPublicHex(t *testing.T, file, name string) []byte {
	t.Helper()
	source, err := os.ReadFile("../../../packages/builder/test/fixtures/" + file)
	if err != nil {
		t.Fatal(err)
	}
	_, decl, _ := strings.Cut(string(source), "export const "+name+" =")
	_, quoted, _ := strings.Cut(decl, "'")
	value, _, _ := strings.Cut(quoted, "'")
	b, err := hex.DecodeString(value)
	if err != nil || len(b) == 0 {
		t.Fatalf("Invalid public fixture %s: %v", name, err)
	}
	return b
}

func escrowFixtureDatum(t *testing.T, open []byte, state int, agent []byte, refund any) []byte {
	t.Helper()
	var root cbor.RawTag
	if err := cbor.Unmarshal(open, &root); err != nil {
		t.Fatal(err)
	}
	var raw []cbor.RawMessage
	if err := cbor.Unmarshal(root.Content, &raw); err != nil {
		t.Fatal(err)
	}
	fields := make([]any, 0, 16)
	for _, f := range raw {
		fields = append(fields, f)
	}
	fields[13] = escrowFixtureConstr(uint64(state))
	if state == escrowSubmitted {
		fields[11] = escrowFixtureConstr(0, fixtureSubmittedAt)
		fields[12] = escrowFixtureConstr(0, bytes.Repeat([]byte{0xcd}, 32))
	}
	if agent != nil {
		fields = append(fields, agent, refund)
	}
	b, err := cbor.Marshal(escrowFixtureConstr(0, fields...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func escrowFixtureConstr(tag uint64, fields ...any) cbor.Tag {
	if len(fields) == 0 {
		fields = []any{}
	}
	return cbor.Tag{Number: 121 + tag, Content: fields}
}

func escrowFixtureAddress(t *testing.T, kind uint8, payment, stake string) string {
	t.Helper()
	p, _ := hex.DecodeString(payment)
	s, _ := hex.DecodeString(stake)
	a, err := common.NewAddressFromParts(kind, common.AddressNetworkMainnet, p, s)
	if err != nil {
		t.Fatal(err)
	}
	return a.String()
}

func escrowFixtureRow(tx, address string, datum []byte, spent bool) map[string]any {
	return map[string]any{"tx_hash": tx, "tx_index": 0, "address": address, "value": "2261030", "is_spent": spent,
		"inline_datum": map[string]string{"bytes": hex.EncodeToString(datum)}}
}

func escrowFixtureTx(tx, spent string, index int, address, credential string) map[string]any {
	return map[string]any{"tx_hash": tx, "inputs": []map[string]any{{"tx_hash": spent, "tx_index": index,
		"payment_addr": map[string]string{"bech32": address, "cred": credential}}}}
}

func escrowFixtureNode(tx, address string, datum []byte, lovelace int64) map[string]any {
	return map[string]any{"transaction": map[string]string{"id": tx}, "index": 0, "address": address,
		"value": map[string]map[string]int64{"ada": {"lovelace": lovelace}}, "datum": hex.EncodeToString(datum)}
}

type escrowFixtureWorld struct {
	root       map[string]any
	candidates []map[string]any
	node       []map[string]any
	txs        map[string]any
}

func (w escrowFixtureWorld) client() *provider.Client {
	return &provider.Client{KoiosURL: "http://fixture.invalid", OgmiosURL: "http://fixture.invalid/node",
		HTTP: &http.Client{Transport: escrowFixtureRoundTrip(w.reply)}}
}

type escrowFixtureRoundTrip func(*http.Request) (*http.Response, error)

func (f escrowFixtureRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (w escrowFixtureWorld) reply(req *http.Request) (*http.Response, error) {
	var body struct {
		Hashes []string `json:"_tx_hashes"`
		Params struct {
			Refs []struct {
				Transaction struct{ ID string } `json:"transaction"`
				Index       int                 `json:"index"`
			} `json:"outputReferences"`
		} `json:"params"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	var result any
	switch req.URL.Path {
	case "/api/v1/utxo_info":
		result = []any{w.root}
	case "/api/v1/credential_utxos":
		result = w.candidates
	case "/api/v1/tx_info":
		rows := []any{}
		for _, h := range body.Hashes {
			if tx, ok := w.txs[h]; ok {
				rows = append(rows, tx)
			}
		}
		result = rows
	case "/node":
		rows := []any{}
		for _, ref := range body.Params.Refs {
			for _, u := range w.node {
				if u["transaction"].(map[string]string)["id"] == ref.Transaction.ID && u["index"] == ref.Index {
					rows = append(rows, u)
				}
			}
		}
		result = map[string]any{"jsonrpc": "2.0", "result": rows}
	default:
		return nil, fmt.Errorf("Unexpected fixture route: %s", req.URL.Path)
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(payload))}, nil
}
