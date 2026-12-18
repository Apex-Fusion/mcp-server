package delegation

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

func TestDecodeMainnetDelegation(t *testing.T) {
	// The live mint's datum from packages/builder/test/fixtures/ledger-read-mainnet.json.
	const captured = "d8799fd8799f581c38abc11175937560b05ab347e6f11ae055931781ce1549dc33b86939d87a80ffd87a805820ea810b914490188b324af165d7a8ec78e103f8f0e214648622af3ba7868e1804581cf20c2a03f53b35dcd35681a44b2d413757f2777344840bf5571365999f536d61726b6574706c6163652e686972652e7631ff9f583f7363726970743a6264643836643961633165366632656636626366383163313435323266383661646131623433386361376165306339306338343539646562ff1b000001a1e5201b281b000001a2092d88320100d8799f5820477ce7ebab4f5802e918480f283cec77940e9d315323187a9aa87e1edf3a2e04ffd8799fd8799f1a005b8d801a014fb1801a05265c00ffffff"
	raw, err := hex.DecodeString(captured)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.Delegator.Type != principalKey || d.Delegate != "ea810b914490188b324af165d7a8ec78e103f8f0e214648622af3ba7868e1804" ||
		d.Parent != "" || d.Purpose != "477ce7ebab4f5802e918480f283cec77940e9d315323187a9aa87e1edf3a2e04" || d.Value == nil ||
		*d.Value != (ValueLimit{6_000_000, 22_000_000, 86_400_000}) || !slices.Equal(PatternsOf(d.Actions), []string{HireAction}) {
		t.Fatalf("unexpected datum: %+v", d)
	}
	for _, tc := range []struct {
		name string
		at   int
		v    p.Data
		want string
	}{
		{"key shape", 3, p.Bytes(d.Delegate), "delegation.delegate_key: expected 28 bytes"},
		{"option shape", 1, p.Constr(1, p.Int(0)), "delegation.parent:"},
		{"unsafe period", 11, p.Option(p.Constr(0, p.Int(1), p.Int(1), p.Int(1<<53))), "delegation.value.period_ms: integer outside the safe range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields, err := p.Fields(datumData(d), 0, 12)
			if err != nil {
				t.Fatal(err)
			}
			fields[tc.at] = tc.v
			invalid, err := p.Encode(p.Constr(0, fields...))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(invalid); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decoder error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDelegatorSignerUsesECMAScriptTrim(t *testing.T) {
	a := delegateArgs{Delegator: strings.Repeat("a1", 32), DelegatorSigner: new("\ufeffcontroller ")}
	if _, signer, err := a.delegatorInput(); err != nil || signer != "controller" {
		t.Fatalf("BOM-prefixed controller = %q, %v", signer, err)
	}
	a.DelegatorSigner = new("\u0085controller")
	if _, _, err := a.delegatorInput(); err == nil {
		t.Fatal("U+0085 is not whitespace in the delegation signer")
	}
}

func TestDelegateAndUndelegateWithDeployedScript(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	const day = 86_400_000
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	parentAgent, childAgent := strings.Repeat("a1", 32), strings.Repeat("a2", 32)
	parentPublic, childPublic := strings.Repeat("b1", 32), strings.Repeat("b2", 32)
	principal := strings.Repeat("c1", 28)
	w.record(t, parentAgent, parentPublic)
	otherPublic := strings.Repeat("b3", 32)
	w.record(t, childAgent, otherPublic, childPublic)
	grant := delegateArgs{
		buildArgs: buildArgs{ChangeAddress: testWallet}, Delegate: did(parentAgent), DelegateKey: parentPublic,
		PrincipalKey: principal, Actions: []string{"marketplace.*", "mcp:tools.*"}, Resources: []string{"*"},
		NotAfter: float64(now + 30*day), Remaining: 1,
	}
	fillLimit := func(a *delegateArgs, perTx, total, period float64) {
		a.Limit = &limitArgs{PerTx: perTx, Total: total, PeriodMS: period}
	}
	fillLimit(&grant, 8, 16, day)
	rootText, err := buildDelegate(ctx, w.client, w.deployment, grant, now)
	if err != nil {
		t.Fatal(err)
	}
	root := testBuildResult(t, rootText)
	w.apply(t, root.transaction, root.Hash, 80)

	resource := EscrowResource(w.deployment.EscrowHash)
	child := delegateArgs{
		buildArgs: grant.buildArgs, Delegate: did(childAgent), DelegateKey: childPublic, Parent: root.Delegation,
		Actions: []string{HireAction}, Resources: []string{resource}, NotAfter: float64(now + day),
	}
	fillLimit(&child, 1.005, 8, day+1)
	for _, tc := range []struct {
		name string
		edit func(*delegateArgs)
		want string
	}{
		{"external pattern is not a prefix", func(a *delegateArgs) { a.Actions = []string{"mcp:tools.read"} }, "no action pattern of the parent"},
		{"limit period cannot be shorter", func(a *delegateArgs) { fillLimit(a, 1.005, 8, day-1) }, "must be at least the parent's"},
		{"parent key is not fresh", func(a *delegateArgs) { a.Delegate, a.DelegateKey = did(parentAgent), parentPublic }, "already uses the delegate key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := child
			tc.edit(&a)
			if _, err := buildDelegate(ctx, w.client, w.deployment, a, now); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	childText, err := buildDelegate(ctx, w.client, w.deployment, child, now)
	if err != nil {
		t.Fatal(err)
	}
	leaf := testBuildResult(t, childText)
	output := leaf.transaction.Outputs()[leaf.Index]
	dat, err := Decode(output.Datum().Cbor())
	if err != nil {
		t.Fatal(err)
	}
	if dat.Parent != root.Delegation || dat.Delegator.ID != parentAgent || dat.DelegateKey != identity.KeyHash(childPublic) || dat.Depth != 2 ||
		dat.Value == nil || dat.Value.PerTx != 1_005_000 || output.Amount().String() != leaf.Lovelace || leaf.Lovelace == "0" {
		t.Fatalf("incorrect narrowed output: datum=%+v, amount=%s", dat, output.Amount())
	}
	w.apply(t, leaf.transaction, leaf.Hash, 90)

	check := func(min float64) checkReceipt {
		t.Helper()
		text, err := checkText(ctx, w.client, w.deployment, checkArgs{Delegation: leaf.Delegation, Action: HireAction, Resource: resource, MinConfirmations: min}, now)
		if err != nil {
			t.Fatal(err)
		}
		var r checkReceipt
		readReceipt(t, text, &r)
		return r
	}
	if r := check(10); !r.Usable || !slices.Equal(r.Chain, []string{leaf.Delegation, root.Delegation}) || r.Confirmations == nil ||
		r.Confirmations.Links[0].Confirmations == nil || *r.Confirmations.Links[0].Confirmations != 10 {
		t.Fatalf("the confirmed child cannot pay: %+v", r)
	}
	if r := check(11); r.Usable || len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "has 10 confirmations") {
		t.Fatalf("confirmation floor used the wrong mint: %+v", r)
	}
	// The other listed key cannot take over the delegation when the selected key is removed.
	w.record(t, childAgent, otherPublic)
	if r := check(0); r.Usable || len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "no longer lists the delegate key "+identity.KeyHash(childPublic)) {
		t.Fatalf("a different key took over the delegation: %+v", r)
	}
	w.record(t, childAgent, otherPublic, childPublic)

	// The root principal can burn the child as its ancestor. Build the transaction but leave the child in the fixture.
	text, err := buildUndelegate(ctx, w.client, w.deployment, undelegateArgs{buildArgs: grant.buildArgs, Delegation: leaf.Delegation, Signer: principal}, now)
	if err != nil {
		t.Fatal(err)
	}
	burnChild := testBuildResult(t, text)
	if burnChild.AuthorityLink != 1 || burnChild.transaction.WitnessSet.WsRedeemers.Len() != 2 {
		t.Fatalf("not an ancestor Undelegate spend and mint: %+v", burnChild)
	}
	text, err = buildUndelegate(ctx, w.client, w.deployment, undelegateArgs{buildArgs: grant.buildArgs, Delegation: root.Delegation}, now)
	if err != nil {
		t.Fatal(err)
	}
	burnRoot := testBuildResult(t, text)
	w.apply(t, burnRoot.transaction, burnRoot.Hash, 95)
	if r := check(0); r.Usable || r.MissingParent != root.Delegation || len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "is missing") {
		t.Fatalf("burning the root did not end the child's authority: %+v", r)
	}
	text, err = getText(ctx, NewReadSession(w.client, w.deployment), leaf.Delegation)
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Live          bool   `json:"live"`
		MissingParent string `json:"missing_parent"`
		Chain         []struct {
			ActionsHex []string `json:"actions_hex"`
		} `json:"chain"`
	}
	readReceipt(t, text, &shown)
	if !shown.Live || shown.MissingParent != root.Delegation || len(shown.Chain) != 1 || !slices.Equal(shown.Chain[0].ActionsHex, []string{encText(HireAction)}) {
		t.Fatalf("bad delegation read after parent burn: %+v", shown)
	}
	if _, _, err := ChainToGap(ctx, w.client, w.deployment, root.Delegation); !errors.Is(err, ErrNotLive) {
		t.Fatalf("burned leaf: %v", err)
	}
}

type checkReceipt struct {
	Usable        bool                `json:"usable"`
	Problems      []string            `json:"problems"`
	Chain         []string            `json:"chain"`
	MissingParent string              `json:"missing_parent"`
	Confirmations *chainConfirmations `json:"confirmations"`
}

type buildReceipt struct {
	Delegation    string `json:"delegation"`
	Hash          string `json:"tx_hash"`
	Index         int    `json:"delegation_output_index"`
	Lovelace      string `json:"delegation_lovelace"`
	AuthorityLink int    `json:"authority_link"`
	transaction   *conway.ConwayTransaction
}

func testBuildResult(t *testing.T, text string) buildReceipt {
	t.Helper()
	var r buildReceipt
	readReceipt(t, text, &r)
	_, wire, ok := strings.Cut(text, "**Unsigned TX CBOR:**\n```\n")
	if !ok {
		t.Fatal("missing transaction CBOR")
	}
	wire, _, _ = strings.Cut(wire, "\n")
	raw, err := hex.DecodeString(wire)
	if err != nil {
		t.Fatal(err)
	}
	r.transaction, err = conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func readReceipt(t *testing.T, text string, v any) {
	t.Helper()
	_, wire, found := strings.Cut(text, "\n```json\n")
	if !found || json.Unmarshal([]byte(strings.TrimSuffix(wire, "\n```")), v) != nil {
		t.Fatalf("missing or invalid JSON in %s", text)
	}
}

const testWallet = "addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y"

// Ogmios parameters use the Vector fixture's PlutusV3 model (protocol-params.fixture.json).
const testParams = `{"minFeeCoefficient":45,"minFeeConstant":{"ada":{"lovelace":156253}},"maxTransactionSize":{"bytes":16384},"maxValueSize":{"bytes":5000},"stakeCredentialDeposit":{"ada":{"lovelace":2000000}},"stakePoolDeposit":500000000,"scriptExecutionPrices":{"memory":"577/10000","cpu":"721/10000000"},"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},"minUtxoDepositCoefficient":4310,"collateralPercentage":150,"maxCollateralInputs":3,"version":{"major":10,"minor":0},"plutusCostModels":{"plutus:v3":[100788,420,1,1,1000,173,0,1,1000,59957,4,1,11183,32,201305,8356,4,16000,100,16000,100,16000,100,16000,100,16000,100,16000,100,100,100,16000,100,94375,32,132994,32,61462,4,72010,178,0,1,22151,32,91189,769,4,2,85848,123203,7305,-900,1716,549,57,85848,0,1,1,1000,42921,4,2,24548,29498,38,1,898148,27279,1,51775,558,1,39184,1000,60594,1,141895,32,83150,32,15299,32,76049,1,13169,4,22100,10,28999,74,1,28999,74,1,43285,552,1,44749,541,1,33852,32,68246,32,72362,32,7243,32,7391,32,11546,32,85848,123203,7305,-900,1716,549,57,85848,0,1,90434,519,0,1,74433,32,85848,123203,7305,-900,1716,549,57,85848,0,1,1,85848,123203,7305,-900,1716,549,57,85848,0,1,955506,213312,0,2,270652,22588,4,1457325,64566,4,20467,1,4,0,141992,32,100788,420,1,1,81663,32,59498,32,20142,32,24588,32,20744,32,25933,32,24623,32,43053543,10,53384111,14333,10,43574283,26308,10,16000,100,16000,100,962335,18,2780678,6,442008,1,52538055,3756,18,267929,18,76433006,8868,18,52948122,18,1995836,36,3227919,12,901022,1,166917843,4307,36,284546,36,158221314,26549,36,74698472,36,333849714,1,254006273,72,2174038,72,2261318,64571,4,207616,8310,4,1293828,28716,63,0,1,1006041,43623,251,0,1,100181,726,719,0,1,100181,726,719,0,1,100181,726,719,0,1,107878,680,0,1,95336,1,281145,18848,0,1,180194,159,1,1,158519,8942,0,1,159378,8813,0,1,107490,3298,1,106057,655,1,1964219,24520,3]}}`

type testRef struct {
	Transaction struct {
		ID string `json:"id"`
	} `json:"transaction"`
	Index int `json:"index"`
}

func (r testRef) key() string { return fmt.Sprintf("%s#%d", r.Transaction.ID, r.Index) }

type testOutput struct {
	testRef
	Address string                      `json:"address"`
	Value   map[string]map[string]int64 `json:"value"`
	Datum   string                      `json:"datum,omitempty"`
	Script  map[string]string           `json:"script,omitempty"`
}

func newOutput(hash string, index int, address string, amount int64) testOutput {
	o := testOutput{Address: address, Value: map[string]map[string]int64{"ada": {"lovelace": amount}}}
	o.Transaction.ID, o.Index = hash, index
	return o
}

type world struct {
	client     *provider.Client
	deployment *deployment.Deployment
	utxos      map[string]testOutput
	heights    map[string]int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	refHash := strings.Repeat("e0", 32)
	values := map[string]string{
		"VECTOR_IDENTITY_CONFIG_SEED": "6c9856c70b1101f1a4e9ceb373188608013416eff48c51f5bb62706a65d41a2a#0",
		"VECTOR_IDENTITY_LEGACY_ROOT": "e4b6b17ce4a8f83aa17d3181ea140d2bd76c0cfa8a7c44ad69543800b4a0df01",
		refEnv:                        refHash + "#2",
	}
	d, err := deployment.Load(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	ref := newOutput(refHash, 2, d.ConfigHolderAddress, 30_000_000)
	ref.Script = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(d.DelegationScript.RawScriptBytes())}
	seed := newOutput(strings.Repeat("e1", 32), 0, testWallet, 60_000_000)
	collateral := newOutput(strings.Repeat("e2", 32), 1, testWallet, 9_000_000)
	w := &world{deployment: d, utxos: map[string]testOutput{ref.key(): ref, seed.key(): seed, collateral.key(): collateral}, heights: make(map[string]int)}
	w.client = &provider.Client{OgmiosURL: "https://node.invalid", KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: w}}
	return w
}

func (w *world) record(t *testing.T, id string, publicKeys ...string) {
	t.Helper()
	keys := make([]identity.Key, len(publicKeys))
	for i, public := range publicKeys {
		keys[i] = identity.Key{KeyType: "Ed25519", Key: public, Purposes: identity.PurposeDelegation}
	}
	raw, err := identity.Encode(identity.Record{
		Controller: strings.Repeat("ba", 32), Status: identity.Status{Type: "Active"}, Lineage: identity.Lineage{Type: "Root"},
		Keys:    keys,
		Parties: []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for ref, out := range w.utxos {
		if out.Address == w.deployment.IdentityAddress && out.Value[w.deployment.IdentityHash][id] == 1 {
			delete(w.utxos, ref)
		}
	}
	out := newOutput(common.Blake2b256Hash(raw).String(), 0, w.deployment.IdentityAddress, 15_000_000)
	out.Datum = hex.EncodeToString(raw)
	out.Value[w.deployment.IdentityHash] = map[string]int64{id: 1}
	w.utxos[out.key()] = out
}

func (w *world) apply(t *testing.T, tx *conway.ConwayTransaction, hash string, height int) {
	t.Helper()
	for _, spent := range tx.Inputs() {
		key := fmt.Sprintf("%s#%d", spent.Id(), spent.Index())
		if _, ok := w.utxos[key]; !ok {
			t.Fatalf("build selected an unknown input %s", key)
		}
		delete(w.utxos, key)
	}
	for i, out := range tx.Outputs() {
		row := newOutput(hash, i, out.Address().String(), out.Amount().Int64())
		if v := out.Datum(); v != nil {
			row.Datum = hex.EncodeToString(v.Cbor())
		}
		if v := out.Assets(); v != nil {
			for _, policy := range v.Policies() {
				assets := make(map[string]int64)
				for _, name := range v.Assets(policy) {
					assets[hex.EncodeToString(name)] = v.Asset(policy, name).Int64()
				}
				row.Value[policy.String()] = assets
			}
		}
		w.utxos[row.key()] = row
		w.heights[row.key()] = height
	}
}

func (w *world) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	send := func(v any) (*http.Response, error) {
		body, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	if req.URL.Host == "index.invalid" {
		switch req.Method + " " + req.URL.Path {
		case "POST /api/v1/asset_utxos":
			return send(json.RawMessage(`[]`)) // The node, not the index hint, decides liveness.
		case "GET /api/v1/tip":
			return send(json.RawMessage(`[{"block_height":100}]`))
		case "POST /api/v1/utxo_info":
			var args struct {
				Refs []string `json:"_utxo_refs"`
			}
			if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
				return nil, err
			}
			rows := make([]map[string]any, 0, len(args.Refs))
			for _, ref := range args.Refs {
				if height, ok := w.heights[ref]; ok {
					out := w.utxos[ref]
					rows = append(rows, map[string]any{"block_height": height, "tx_hash": out.Transaction.ID, "tx_index": out.Index})
				}
			}
			return send(rows)
		}
		return nil, fmt.Errorf("unexpected index request %s %s", req.Method, req.URL.Path)
	}
	if req.URL.Host != "node.invalid" || req.Method != http.MethodPost {
		return nil, errors.New("unexpected request outside the fixture")
	}
	var query struct {
		Method string `json:"method"`
		Params struct {
			Addresses []string  `json:"addresses"`
			Refs      []testRef `json:"outputReferences"`
		} `json:"params"`
	}
	if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
		return nil, err
	}
	var result any
	switch query.Method {
	case "queryNetwork/startTime":
		result = "2025-08-29T16:40:00Z"
	case "queryLedgerState/protocolParameters":
		result = json.RawMessage(testParams)
	case "queryLedgerState/utxo":
		rows := make([]testOutput, 0)
		for _, row := range w.utxos {
			if slices.Contains(query.Params.Addresses, row.Address) || slices.Contains(query.Params.Refs, row.testRef) {
				rows = append(rows, row)
			}
		}
		result = rows
	default:
		return nil, fmt.Errorf("unexpected node RPC %s; scripts run locally and nothing is submitted", query.Method)
	}
	return send(map[string]any{"result": result})
}
