package identity

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const otherAddress = "addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y"

type httpFunc func(*http.Request) (*http.Response, error)

func (f httpFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type testOutput map[string]any

func nodeOutput(hash, address, datum, policy string, names map[string]int64) testOutput {
	return testOutput{
		"transaction": map[string]string{"id": hash}, "index": 0, "address": address, "datum": datum,
		"value": map[string]any{"ada": map[string]int64{"lovelace": 10_000_000}, policy: names},
	}
}

func chainFixture(t *testing.T, hints map[string]string, byRef map[string]testOutput, byAddress map[string][]testOutput) *provider.Client {
	t.Helper()
	return &provider.Client{KoiosURL: "https://koios.invalid", OgmiosURL: "https://node.invalid", HTTP: &http.Client{
		Transport: httpFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			var reply any
			if req.URL.Path == "/api/v1/asset_utxos" {
				var query struct {
					Assets [][2]string `json:"_asset_list"`
				}
				if err := json.NewDecoder(req.Body).Decode(&query); err != nil || len(query.Assets) != 1 {
					return nil, errors.New("invalid asset query")
				}
				if hint := hints[query.Assets[0][1]]; hint != "" {
					reply = []map[string]any{{"tx_hash": hint, "tx_index": 0}}
				} else {
					reply = []any{}
				}
			} else {
				var query struct {
					Method string
					Params struct {
						Addresses        []string
						OutputReferences []struct{ Transaction struct{ ID string } }
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&query); err != nil || query.Method != "queryLedgerState/utxo" {
					return nil, errors.New("invalid node query")
				}
				rows := []testOutput{}
				if refs := query.Params.OutputReferences; len(refs) == 1 {
					if out := byRef[refs[0].Transaction.ID]; out != nil {
						rows = append(rows, out)
					}
				} else if addresses := query.Params.Addresses; len(addresses) == 1 {
					rows = append(rows, byAddress[addresses[0]]...)
				}
				reply = map[string]any{"result": rows}
			}
			body, err := json.Marshal(reply)
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		}),
	}}
}

func referenceDeployment(t *testing.T) *deployment.Deployment {
	t.Helper()
	// The Aiken v1.1.21 deployment inputs pinned in identity-scripts.test.ts.
	d, err := deployment.Load(func(name string) string {
		switch name {
		case "VECTOR_IDENTITY_LEGACY_ROOT":
			return strings.Repeat("a1", 32)
		case "VECTOR_IDENTITY_CONFIG_SEED":
			return strings.Repeat("5d", 32) + "#2"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestIdentityNodeTokenAndAncestry(t *testing.T) {
	d := referenceDeployment(t)
	id, parent := strings.Repeat("ae", 32), strings.Repeat("88", 32)
	childTx, parentTx := strings.Repeat("a0", 32), strings.Repeat("b0", 32)
	hintTx := strings.Repeat("10", 32)
	wrongQuantity := nodeOutput(hintTx, d.IdentityAddress, fullGolden, d.IdentityHash, map[string]int64{id: 2})
	wrongAddress := nodeOutput(strings.Repeat("20", 32), otherAddress, fullGolden, d.IdentityHash, map[string]int64{id: 1})
	extraToken := nodeOutput(strings.Repeat("30", 32), d.IdentityAddress, fullGolden, d.IdentityHash, map[string]int64{id: 1, parent: 1})
	child := nodeOutput(childTx, d.IdentityAddress, fullGolden, d.IdentityHash, map[string]int64{id: 1})
	child["value"].(map[string]any)[deployment.LegacyRegistryPolicyID] = map[string]int64{"00": 2}
	ended := nodeOutput(parentTx, d.IdentityAddress, retiredGolden, d.IdentityHash, map[string]int64{parent: 1})
	c := chainFixture(t, map[string]string{id: hintTx, parent: parentTx}, map[string]testOutput{hintTx: wrongQuantity, parentTx: ended},
		map[string][]testOutput{d.IdentityAddress: {wrongQuantity, wrongAddress, extraToken, child}})
	entries, err := WithAncestors(t.Context(), c, d, id, "record")
	if err != nil || len(entries) != 2 {
		t.Fatalf("records = %d, %v; want child and its parent", len(entries), err)
	}
	if entries[0].ID != id || ledger.Ref(entries[0].UTxO) != childTx+"#0" || entries[1].ID != parent || ledger.Ref(entries[1].UTxO) != parentTx+"#0" {
		t.Fatalf("node accepted a counterfeit token output or used the wrong chain order: %s, %s", ledger.Ref(entries[0].UTxO), ledger.Ref(entries[1].UTxO))
	}
	if got, err := Effective(entries[0].Record, ByID(entries), fixtureCreated, fixtureCreated+60_000); err != nil || got != "Retired" {
		t.Fatalf("child of a retired record = %s, %v", got, err)
	}
}

func TestIdentityRecordReadRefusals(t *testing.T) {
	d := referenceDeployment(t)
	id, tx := strings.Repeat("ae", 32), strings.Repeat("a0", 32)
	out := func(datum string) []testOutput {
		return []testOutput{nodeOutput(tx, d.IdentityAddress, datum, d.IdentityHash, map[string]int64{id: 1})}
	}
	for _, tc := range []struct {
		name, id string
		rows     []testOutput
		want     string
	}{
		{"missing", id, nil, "No parent record"},
		{"non-canonical", strings.ToUpper(id), nil, "not an identifier"},
		{"no inline datum", id, out(""), "has no inline datum"},
		{"incorrect datum", id, out("d87980"), "does not decode: decodeIdentityDatum: record: expected 14 fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := chainFixture(t, nil, nil, map[string][]testOutput{d.IdentityAddress: tc.rows})
			_, err := Require(t.Context(), c, d, tc.id, "parent record")
			var refusal *ReadRefusal
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Require = %v, want record refusal %q", err, tc.want)
			}
		})
	}
}

func TestIdentityConfigAuthenticity(t *testing.T) {
	d := referenceDeployment(t)
	// The public identity-world.ts Module-1 reference script has this hash.
	const m1 = "186e32faa80a26810392fda6d559c7ed4721a65ce1c9d4ef3e1c87b4"
	tx, fakeTx := strings.Repeat("c0", 32), strings.Repeat("e0", 32)
	addr, policy, name := d.ConfigHolderAddress, d.ConfigSealHash, deployment.ConfigTokenName
	wrongDatum := nodeOutput(tx, addr, "d87980", policy, map[string]int64{name: 1})
	authentic := nodeOutput(tx, addr, "581c"+m1, policy, map[string]int64{name: 1})
	decoys := []testOutput{
		nodeOutput(fakeTx, otherAddress, "581c"+m1, policy, map[string]int64{name: 1}),
		nodeOutput(fakeTx, addr, "581c"+m1, d.IdentityHash, map[string]int64{name: 1}),
		nodeOutput(fakeTx, addr, "581c"+m1, policy, map[string]int64{"00": 1}),
		nodeOutput(fakeTx, addr, "581c"+m1, policy, map[string]int64{name: 2}),
	}
	for _, tc := range []struct {
		name      string
		row       testOutput
		wantError string
	}{
		{"sealed", authentic, ""},
		{"wrong inline datum", wrongDatum, "has no 28-byte Module-1 hash as its inline datum"},
		{"not sealed", nil, "has no configuration record yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := decoys
			if tc.row != nil {
				rows = append(rows, tc.row)
			}
			c := chainFixture(t, nil, nil, map[string][]testOutput{addr: rows})
			u, got, err := Config(t.Context(), c, d)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Config = %q, %v; want error %q", got, err, tc.wantError)
				}
			} else if err != nil || got != m1 || ledger.Ref(u) != tx+"#0" {
				t.Fatalf("Config = %q, %v; want sealed Module-1 hash %s", got, err, m1)
			}
		})
	}
}
