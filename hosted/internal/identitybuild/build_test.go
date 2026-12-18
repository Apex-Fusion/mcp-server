package identitybuild

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const fixtureWallet = "addr1qylasu4y34ccwt8hv55tkswa9fthtck9xtppvc4y03kwhaztd0jlxdzk72zj8mgy6x4269v9gytkgffh3k8d3l8987yqu5c35z"
const fixtureSeed = "e17a2ebab8eae3850f959290041b3bef3f3597584f8cf4a728e14777dddb8c32"
const legacyGolden = "d8799fd8799f581caaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaff4c4c6567616379204167656e74582041207265636f7264206f6620746865206c65676163792072656769737472792e9f53646f63756d656e742d65787472616374696f6eff46637573746f6d582068747470733a2f2f6c65676163792e6578616d706c652e6f72672f6167656e741b00000198d9c19800ff"

var fixtureNow = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
var fixtureIDs = []string{strings.Repeat("11", 32), strings.Repeat("22", 32), strings.Repeat("33", 32), strings.Repeat("44", 32), strings.Repeat("55", 32)}

type nodeOutput struct {
	TxID        string            `json:"txId"`
	OutputIndex int               `json:"outputIndex"`
	Address     string            `json:"address"`
	Value       map[string]any    `json:"value"`
	Datum       string            `json:"datum,omitempty"`
	DatumHash   string            `json:"datumHash,omitempty"`
	Script      map[string]string `json:"script,omitempty"`
}

type nodeRef struct {
	Transaction struct {
		ID string `json:"id"`
	} `json:"transaction"`
	Index int `json:"index"`
}

type identityNode struct {
	params  map[string]any
	outputs []nodeOutput
	m1      string
	rewards *int64
}

func (f *identityNode) RoundTrip(req *http.Request) (*http.Response, error) {
	var rpc struct {
		Method string `json:"method"`
		Params struct {
			Addresses []string  `json:"addresses"`
			Refs      []nodeRef `json:"outputReferences"`
		} `json:"params"`
	}
	defer req.Body.Close()
	if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
		return nil, err
	}
	var result any
	switch req.URL.Path {
	case "/api/v1/asset_utxos", "/api/v1/account_info":
		result = []any{}
	case "/api/v1/datum_info":
		result = []map[string]string{{"bytes": legacyGolden}}
	case "/ogmios":
		var value any
		switch rpc.Method {
		case "queryNetwork/startTime":
			value = time.UnixMilli(1756485600000).UTC().Format(time.RFC3339)
		case "queryLedgerState/protocolParameters":
			value = f.params
		case "queryLedgerState/utxo":
			rows := []nodeOutput{}
			for _, out := range f.outputs {
				if slices.Contains(rpc.Params.Addresses, out.Address) || slices.ContainsFunc(rpc.Params.Refs, func(r nodeRef) bool {
					return r.Transaction.ID == out.TxID && r.Index == out.OutputIndex
				}) {
					rows = append(rows, out)
				}
			}
			value = rows
		case "queryLedgerState/rewardAccountSummaries":
			value = []any{}
			if f.rewards != nil {
				value = []any{map[string]any{"credential": f.m1, "rewards": adaValue(*f.rewards)}}
			}
		default:
			return nil, fmt.Errorf("unexpected fixture RPC %q", rpc.Method)
		}
		result = map[string]any{"result": value}
	default:
		return nil, fmt.Errorf("unexpected fixture path %q", req.URL.Path)
	}
	raw, err := json.Marshal(result)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw)), Header: http.Header{}}, err
}

func adaValue(amount int64) map[string]any {
	return map[string]any{"ada": map[string]int64{"lovelace": amount}}
}

func tokenValue(amount int64, policy, id string) map[string]any {
	v := adaValue(amount)
	v[policy] = map[string]int64{id: 1}
	return v
}

func fixtureNodeParameters(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/builder/test/fixtures/protocol-params.fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var pp map[string]json.RawMessage
	if err := json.Unmarshal(raw, &pp); err != nil {
		t.Fatal(err)
	}
	decimal := func(name string) json.Number {
		var v struct {
			Number json.Number `json:"__bigint"`
		}
		if err := json.Unmarshal(pp[name], &v); err != nil {
			t.Fatal(err)
		}
		return v.Number
	}
	return map[string]any{
		"version":           map[string]int{"major": 10, "minor": 0},
		"minFeeCoefficient": pp["minFeeA"], "minFeeConstant": pp["minFeeB"],
		"maxTransactionSize": pp["maxTxSize"], "maxValueSize": pp["maxValSize"],
		"stakeCredentialDeposit": decimal("keyDeposit"), "stakePoolDeposit": decimal("poolDeposit"),
		"minUtxoDepositCoefficient":       decimal("coinsPerUtxoByte"),
		"scriptExecutionPrices":           map[string]json.RawMessage{"memory": pp["priceMem"], "cpu": pp["priceStep"]},
		"maxExecutionUnitsPerTransaction": map[string]json.Number{"memory": decimal("maxTxExMem"), "cpu": decimal("maxTxExSteps")},
		"maxCollateralInputs":             pp["maxCollateralInputs"], "collateralPercentage": pp["collateralPercentage"],
		"minFeeReferenceScripts": map[string]any{"base": pp["minFeeRefScriptCostPerByte"], "range": 25600, "multiplier": "6/5"},
		"plutusCostModels":       pp["costModels"],
	}
}

func fixtureBuilder(t *testing.T) (*builder, *identityNode) {
	t.Helper()
	ref := strings.Repeat("e0", 32)
	root := identity.AllowlistRoot(fixtureIDs)
	d, err := deployment.Load(func(name string) string {
		return map[string]string{
			"VECTOR_IDENTITY_LEGACY_ROOT": root, "VECTOR_IDENTITY_CONFIG_SEED": strings.Repeat("5d", 32) + "#2",
			"VECTOR_IDENTITY_REF_UTXO": ref + "#0", "VECTOR_IDENTITY_MODULE1_REF_UTXO": ref + "#6",
		}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	// Same accepting Module-1 script as identity-world.ts. The identity and legacy scripts are real.
	always := common.PlutusV3Script{0x45, 0x01, 0x01, 0x00, 0x24, 0x99}
	m1 := always.Hash().String()
	configDatum, err := p.Encode(p.Bytes(m1))
	if err != nil {
		t.Fatal(err)
	}
	scriptRef := func(script common.PlutusV3Script) map[string]string {
		return map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(script)}
	}
	refAddress, err := common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, make([]byte, 28), nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &identityNode{params: fixtureNodeParameters(t), m1: m1, rewards: new(int64(0)), outputs: []nodeOutput{
		{TxID: fixtureSeed, Address: fixtureWallet, Value: adaValue(1_000_000_000)},
		{TxID: fixtureSeed, OutputIndex: 1, Address: fixtureWallet, Value: adaValue(5_000_000)},
		{TxID: ref, Address: refAddress.String(), Value: adaValue(60_000_000), Script: scriptRef(d.IdentityScript)},
		{TxID: ref, OutputIndex: 6, Address: refAddress.String(), Value: adaValue(60_000_000), Script: scriptRef(always)},
		{TxID: strings.Repeat("c0", 32), Address: d.ConfigHolderAddress, Value: tokenValue(2_000_000, d.ConfigSealHash, deployment.ConfigTokenName), Datum: hex.EncodeToString(configDatum)},
	}}
	c := &provider.Client{HTTP: &http.Client{Transport: f}, OgmiosURL: "https://ledger.invalid/ogmios", KoiosURL: "https://ledger.invalid"}
	return &builder{ctx: t.Context(), node: c, deployment: d, now: fixtureNow}, f
}

func fixtureRoot() identity.Record {
	return identity.Record{
		Controller: strings.Repeat("01", 32), Lineage: identity.Lineage{Type: "Root"}, Status: identity.Status{Type: "Active"},
		Name: textHex("Test Agent"), Endpoint: textHex("https://agent.example"), CreatedAt: fixtureNow - monthMS,
		Parties: []identity.Party{{Role: "Accountable", Signer: controllerSet, Rights: 3, NotBefore: fixtureNow - monthMS}},
	}
}

func fixtureRecord(t *testing.T, d *deployment.Deployment, id string, record identity.Record, index int) nodeOutput {
	t.Helper()
	wire, err := identity.Encode(record)
	if err != nil {
		t.Fatal(err)
	}
	return nodeOutput{
		TxID: strings.Repeat("01", 32), OutputIndex: index, Address: d.IdentityAddress,
		Value: tokenValue(minRecord, d.IdentityHash, id), Datum: hex.EncodeToString(wire),
	}
}

func builtTx(t *testing.T, built ledger.Build) *conway.ConwayTransaction {
	t.Helper()
	raw, err := hex.DecodeString(built.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestIdentityRegisterWithParentAndFullConsent(t *testing.T) {
	b, f := fixtureBuilder(t)
	parent := fixtureRoot()
	parent.SubagentEpoch = 3
	parentID := fixtureIDs[3]
	f.outputs = append(f.outputs, fixtureRecord(t, b.deployment, parentID, parent, 0))
	// Separate the record, parent key, wallet key and script consent.
	in := registerInput{newInput: newInput{buildInput: buildInput{ChangeAddress: fixtureWallet},
		profileInput: profileInput{Name: new("Child")}, Controller: strings.Repeat("02", 32),
		Parties: []partyInput{{partyRefInput: partyRefInput{"Accountable", "controller"}}, {partyRefInput: partyRefInput{"Responsible", "module1"}}},
	}, Parent: &parentID}
	for _, balance := range []int64{0, 1_234_567} {
		f.rewards = &balance
		r, err := b.buildRegister(in)
		if err != nil {
			t.Fatal(err)
		}
		tx := builtTx(t, r.tx)
		out := tx.Outputs()[r.index]
		record, err := identity.Decode(out.Datum().Cbor())
		if err != nil {
			t.Fatal(err)
		}
		want := identity.Lineage{Type: "Subagent", Parent: parentID, ParentEpoch: 3, Depth: 1}
		if record.Lineage != want || record.CreatedAt != fixtureNow+30*60_000 || record.Parties[0].NotBefore != fixtureNow-60_000 || out.Amount().Int64() != minRecord {
			t.Fatalf("wrong child output: %+v, %s AP3X", record, out.Amount())
		}
		if r.seed != fixtureSeed+"#0" || !slices.ContainsFunc(tx.Inputs(), func(in common.TransactionInput) bool { return in.Id().String() == fixtureSeed && in.Index() == 0 }) {
			t.Fatal("the largest wallet output must be consumed as the seed")
		}
		if len(tx.Withdrawals()) != 1 || len(tx.ReferenceInputs()) != 4 || len(tx.RequiredSigners()) != 2 || tx.WitnessSet.WsRedeemers.Len() != 2 {
			t.Fatalf("missing input, signer or withdrawal in child transaction: %v, %v", tx.ReferenceInputs(), tx.Withdrawals())
		}
		for reward, amount := range tx.Withdrawals() {
			if reward.Type() != common.AddressTypeNoneScript || reward.StakeKeyHash().String() != f.m1 || amount.Int64() != balance {
				t.Fatalf("wrong reward withdrawal: %s %s", reward, amount)
			}
		}
		if !slices.Equal(r.signers[0].Roles, []string{"controller", "party 1 (Accountable) (the controller)"}) || r.signers[1].KeyHash != identity.KeyHash(parent.Controller) || !slices.Equal(r.signers[2].Roles, []string{ledger.WalletRole}) {
			t.Fatalf("wrong signer roles: %+v", r.signers)
		}
		minFee := 156253 + 45*int64(len(r.tx.CBOR)/2) + 15*int64(len(b.deployment.IdentityScript))
		for _, rd := range tx.WitnessSet.WsRedeemers.Iter() {
			minFee += rd.ExUnits.Memory*577/10000 + rd.ExUnits.Steps*721/10000000
		}
		if r.tx.Fee < minFee {
			t.Fatalf("fee %d does not cover execution and reference fees (at least %d)", r.tx.Fee, minFee)
		}
	}
	// Read the real account state rather than defaulting to a zero withdrawal.
	b.m1 = ""
	f.rewards = nil
	_, err := b.buildRegister(in)
	if err == nil || !strings.Contains(err.Error(), "is not registered on the ledger, so the withdrawal by which Module-1 consents cannot be built") {
		t.Fatalf("unregistered credential: %v", err)
	}
}

func TestIdentityAdoptLegacyDatum(t *testing.T) {
	b, f := fixtureBuilder(t)
	var oldPolicy, newPolicy common.Blake2b224
	if err := oldPolicy.UnmarshalText([]byte(deployment.LegacyRegistryPolicyID)); err != nil {
		t.Fatal(err)
	}
	if err := newPolicy.UnmarshalText([]byte(b.deployment.IdentityHash)); err != nil {
		t.Fatal(err)
	}
	legacyAddress, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, oldPolicy.Bytes(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := fixtureIDs[0]
	old := nodeOutput{TxID: strings.Repeat("1e", 32), Address: legacyAddress.String(), Value: tokenValue(minRecord, oldPolicy.String(), id), Datum: legacyGolden}
	f.outputs = append(f.outputs, old)
	proof, err := identity.AllowlistProof(fixtureIDs, id)
	if err != nil {
		t.Fatal(err)
	}
	in := adoptInput{DID: legacyDID(id), Proof: &proof, newInput: newInput{buildInput: buildInput{ChangeAddress: fixtureWallet},
		Controller: fixtureRoot().Controller, Parties: []partyInput{{partyRefInput: partyRefInput{"Accountable", "controller"}}},
	}}
	r, err := b.buildAdopt(in)
	if err != nil {
		t.Fatal(err)
	}
	tx := builtTx(t, r.tx)
	mint := tx.AssetMint()
	name, _ := hex.DecodeString(id)
	owner := tx.Outputs()[r.ownerIndex].Address()
	if mint == nil || mint.Asset(oldPolicy, name).Int64() != -1 || mint.Asset(newPolicy, name).Int64() != 1 || !slices.ContainsFunc(tx.Inputs(), func(in common.TransactionInput) bool { return in.Id().String() == old.TxID }) {
		t.Fatalf("adoption must spend and burn the old token and mint the same identifier: %v, %v", tx.Inputs(), mint)
	}
	if owner.Type() != common.AddressTypeKeyNone || owner.PaymentKeyHash().String() != strings.Repeat("aa", 28) || tx.Outputs()[r.ownerIndex].Amount().Int64() != legacyOwnerPayment {
		t.Fatalf("adoption must pay one output of 10 AP3X to the old owner: %s", owner)
	}
	if len(tx.WitnessSet.WsPlutusV3Scripts.Items()) != 1 || len(tx.WitnessSet.WsPlutusData.Items()) != 0 || tx.WitnessSet.WsRedeemers.Len() != 3 {
		t.Fatal("adoption needs one attached legacy script, no redundant datum witness and three script actions")
	}
	if r.id != id || r.record.Name != textHex("Legacy Agent") || r.profileFrom["endpoint"] != "legacy" || !slices.Equal(r.signers[0].Roles, []string{"legacy owner"}) {
		t.Fatalf("wrong adopted profile or owner: %+v, %+v", r.record, r.signers)
	}
	// The deployed Burn requires an inline old datum. Its witness does not make
	// a hash-only output spendable, even though the builder can read the profile.
	wire, err := hex.DecodeString(legacyGolden)
	if err != nil {
		t.Fatal(err)
	}
	hashed := old
	hashed.Datum, hashed.DatumHash = "", common.Blake2b256Hash(wire).String()
	row := len(f.outputs) - 1
	f.outputs[row] = hashed
	if _, err := b.buildAdopt(in); err == nil || !strings.Contains(err.Error(), "hash="+oldPolicy.String()+", tag=1") {
		t.Fatalf("the legacy Burn must judge a hash-only record, after its datum is resolved: %v", err)
	}
	f.outputs[row] = old
	in.Proof = new([]string{})
	_, err = b.buildAdopt(in)
	if err == nil || !strings.Contains(err.Error(), "it does not lead to the deployment's root") {
		t.Fatalf("unproven adoption: %v", err)
	}
}

func TestIdentityRecoveryWindowAndSigners(t *testing.T) {
	b, f := fixtureBuilder(t)
	id := fixtureIDs[0]
	record := fixtureRoot()
	guardianA, guardianB := strings.Repeat("04", 28), strings.Repeat("05", 28)
	for _, key := range []string{guardianA, guardianB} {
		record.Parties = append(record.Parties, identity.Party{
			Role: "Guardian", Signer: identity.Signer{Type: "KeyHash", Hash: key}, NotBefore: record.CreatedAt, Rights: 4,
		})
	}
	record.GuardianThreshold = 2
	f.outputs = append(f.outputs, fixtureRecord(t, b.deployment, id, record, 0))
	input := recordInput{buildInput{ChangeAddress: fixtureWallet}, did(id)}
	newController := strings.Repeat("06", 32)
	refs := []guardianRef{{hash: guardianA}, {index: new(whole(2))}}
	start := func(current identity.Entry, w validity) (spendPlan, error) {
		return recoveryStart(current, w, newController, refs)
	}
	started, err := b.buildSpend(input, start)
	if err != nil {
		t.Fatal(err)
	}
	startTx := builtTx(t, started.tx)
	if !slices.Equal(started.guardians, []int{1, 2}) || len(startTx.RequiredSigners()) != 3 || started.signers[0].KeyHash != guardianA || started.signers[1].KeyHash != guardianB || started.signers[2].KeyHash != identity.KeyHash(newController) {
		t.Fatalf("wrong recovery start signers or indices: %+v", started.signers)
	}
	pending := started.next.PendingRecovery
	if pending == nil || pending.EffectiveAfter != b.window.hi+weekMS {
		t.Fatalf("recovery delay did not start at the end of the window: %+v", pending)
	}
	for _, r := range startTx.WitnessSet.WsRedeemers.Iter() {
		// Aiken identity_spend_recover_init golden, with guardians at indices 1 and 2.
		if got := hex.EncodeToString(r.Data.Cbor()); got != "d905029f9f0102ffff" {
			t.Fatalf("wrong RecoverInit redeemer: %s", got)
		}
	}
	f.outputs[len(f.outputs)-1] = fixtureRecord(t, b.deployment, id, started.next, 0)
	_, err = b.buildSpend(input, recoveryComplete)
	if err == nil || !strings.Contains(err.Error(), "build it at or after "+time.UnixMilli(pending.EffectiveAfter+60_000).UTC().Format("2006-01-02T15:04:05.000Z")) {
		t.Fatalf("wrong early recovery refusal: %v", err)
	}
	cancelled, err := b.buildSpend(input, func(current identity.Entry, w validity) (spendPlan, error) { return recoveryCancel(current, w, refs) })
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.next.PendingRecovery != nil || len(builtTx(t, cancelled.tx).RequiredSigners()) != 2 {
		t.Fatalf("cancellation must clear recovery and need the guardians only: %+v", cancelled)
	}
	b.now = pending.EffectiveAfter + 60_000
	completed, err := b.buildSpend(input, recoveryComplete)
	if err != nil {
		t.Fatal(err)
	}
	completeTx := builtTx(t, completed.tx)
	out, err := identity.Decode(completeTx.Outputs()[completed.index].Datum().Cbor())
	if err != nil {
		t.Fatal(err)
	}
	if out.Controller != newController || out.SubagentEpoch != 1 || out.PendingRecovery != nil || len(completeTx.RequiredSigners()) != 0 || len(completed.signers) != 1 || !slices.Equal(completed.signers[0].Roles, []string{ledger.WalletRole}) {
		t.Fatalf("recovery must take effect with only the wallet signature: %+v, %v", out, completed.signers)
	}
}

func TestIdentityUpdateConsentKeepsOldAppointment(t *testing.T) {
	record := fixtureRoot()
	m1 := identity.Signer{Type: "Script", Hash: strings.Repeat("66", 28)}
	old := identity.Party{Role: "Accountable", Signer: m1, NotBefore: record.CreatedAt, Rights: 3}
	record.Parties = append(record.Parties, old)
	newParty := partySpec{party: identity.Party{Role: "Responsible", Signer: m1, Rights: 1}}
	current := identity.Entry{ID: fixtureIDs[0], Record: record}
	w := validity{fixtureNow - 60_000, fixtureNow + 30*60_000}
	valid := updateSpec{addParties: []partySpec{newParty}}
	plan, err := planUpdate(current, w, valid)
	if err != nil || !plan.appoint || plan.next.Parties[2].NotBefore != w.lo {
		t.Fatalf("new party must get consent while keeping old one: %v, %+v", err, plan)
	}
	valid.announceRemoval = []notice{{partyRef: partyRef{"Accountable", m1}}}
	_, err = planUpdate(current, w, valid)
	want := "Module-1 would not consent to this appointment: the Accountable Party (Module-1 (" + m1.Hash + ")) that the record already has must stay unchanged in the same transaction (Part 2 Section 3.8)."
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}
