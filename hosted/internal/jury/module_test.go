package jury

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const moduleSlotZero = 1756485600000

func moduleFixture(t *testing.T, name string, target any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../../packages/builder/test/fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

type moduleFixtureOutput struct {
	Ref, Address, Lovelace, Datum string
	Assets                        map[string]string
	Script                        string `json:"-"`
}

func (u moduleFixtureOutput) wire() map[string]any {
	hash, idx, _ := strings.Cut(u.Ref, "#")
	value := map[string]any{"ada": map[string]any{"lovelace": json.Number(u.Lovelace)}}
	for unit, amount := range u.Assets {
		policy, name := unit[:56], unit[56:]
		assets, ok := value[policy].(map[string]json.Number)
		if !ok {
			assets = make(map[string]json.Number)
			value[policy] = assets
		}
		assets[name] = json.Number(amount)
	}
	row := map[string]any{"transaction": map[string]string{"id": hash}, "index": json.Number(idx), "address": u.Address, "value": value}
	if u.Datum != "" {
		row["datum"] = u.Datum
	}
	if u.Script != "" {
		row["script"] = map[string]string{"language": "plutus:v3", "cbor": u.Script}
	}
	return row
}

func moduleFixtureClient(t *testing.T, outputs []moduleFixtureOutput, other http.HandlerFunc) *provider.Client {
	t.Helper()
	var fixture struct{ CostModels map[string][]int64 }
	moduleFixture(t, "protocol-params.fixture.json", &fixture)
	params := map[string]any{
		"minFeeCoefficient": 45, "minFeeConstant": 156253, "maxTransactionSize": 16384, "maxValueSize": 5000,
		"stakeCredentialDeposit": 500_000_000, "stakePoolDeposit": 5_000_000_000_000, "minUtxoDepositCoefficient": 4310,
		"collateralPercentage": 150, "maxCollateralInputs": 3, "scriptExecutionPrices": map[string]string{"memory": "577/10000", "cpu": "721/10000000"},
		"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
		"version":                         map[string]int{"major": 10}, "plutusCostModels": fixture.CostModels,
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/asset_utxos" {
			fmt.Fprint(w, "[]")
			return
		}
		if r.URL.Path != "/" && other != nil {
			other(w, r)
			return
		}
		var request struct {
			Method string
			Params struct {
				Addresses        []string
				OutputReferences []struct {
					Transaction struct{ ID string }
					Index       uint32
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch request.Method {
		case "queryLedgerState/protocolParameters":
			result = params
		case "queryNetwork/startTime":
			result = time.UnixMilli(moduleSlotZero).UTC().Format(time.RFC3339)
		case "queryLedgerState/utxo":
			rows := make([]map[string]any, 0)
			for _, u := range outputs {
				match := slices.Contains(request.Params.Addresses, u.Address)
				for _, ref := range request.Params.OutputReferences {
					match = match || u.Ref == fmt.Sprintf("%s#%d", ref.Transaction.ID, ref.Index)
				}
				if match {
					rows = append(rows, u.wire())
				}
			}
			result = rows
		default:
			t.Errorf("Unexpected request: %s %s", r.URL.Path, request.Method)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"result": result}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(node.Close)
	return &provider.Client{HTTP: node.Client(), OgmiosURL: node.URL, KoiosURL: node.URL}
}

func moduleMainnetReferences(t *testing.T) (Module1Deployment, []moduleFixtureOutput) {
	t.Helper()
	var manifest map[string]any
	moduleFixture(t, "module1-mainnet-manifest.json", &manifest)
	m, err := module1FromManifest(manifest, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	refAddress := manifest["reference_address"].(string)
	module := manifest["module1"].(map[string]any)
	holder := module["records_holder"].(map[string]any)["address"].(string)
	refsToken := m.RefsTokenPolicy + module["refs_token_name"].(string)
	params := manifest["parameters"].(map[string]any)["protocol_params_cbor"].(string)
	juryPool := manifest["hashes"].(map[string]any)["jury_pool"].(string)
	var scripts struct{ Claim, Challenge struct{ CompiledCode string } }
	moduleFixture(t, "module1-mainnet-scripts.json", &scripts)
	cross, err := p.Encode(p.Constr(0, p.Bytes(m.Claim.Hash), p.Bytes(m.Challenge.Hash), p.Bytes(juryPool)))
	if err != nil {
		t.Fatal(err)
	}
	return m, []moduleFixtureOutput{
		{Ref: m.Claim.Ref, Address: refAddress, Lovelace: "60000000", Script: scripts.Claim.CompiledCode},
		{Ref: m.Challenge.Ref, Address: refAddress, Lovelace: "90000000", Script: scripts.Challenge.CompiledCode},
		{Ref: m.CrossRefs, Address: holder, Lovelace: "2000000", Datum: hex.EncodeToString(cross), Assets: map[string]string{refsToken: "1"}},
		{Ref: m.Params, Address: holder, Lovelace: "2000000", Datum: params},
	}
}

func moduleCheckFee(t *testing.T, tx *conway.ConwayTransaction, scriptBytes int) {
	t.Helper()
	var fields []cbor.RawMessage
	if _, err := cbor.DecodeExact(tx.Cbor(), &fields); err != nil {
		t.Fatal(err)
	}
	witness := tx.WitnessSet
	witness.SetCbor(nil)
	witness.VkeyWitnesses = cbor.NewSetType([]common.VkeyWitness{{Vkey: make([]byte, 32), Signature: make([]byte, 64)}}, true)
	withKey, err := cbor.Encode(&witness)
	if err != nil {
		t.Fatal(err)
	}
	signedBytes := len(tx.Cbor()) - len(fields[1]) + len(withKey)
	var execution int64
	for _, r := range tx.WitnessSet.WsRedeemers.Iter() {
		execution += 577_000*r.ExUnits.Memory + 721*r.ExUnits.Steps
	}
	// All scripts in this fixture fit in the first Conway fee tier.
	minimum := int64(45*signedBytes+156253+15*scriptBytes) + (execution+9_999_999)/10_000_000
	if fee := tx.Fee().Int64(); fee < minimum {
		t.Fatalf("Fee %d is below the signed ledger minimum %d with %d reference-script bytes", fee, minimum, scriptBytes)
	}
}

func moduleFixtureAddress(t *testing.T, typ uint8, payment, stake string) string {
	t.Helper()
	pay, _ := hex.DecodeString(payment)
	st, _ := hex.DecodeString(stake)
	address, err := common.NewAddressFromParts(typ, 1, pay, st)
	if err != nil {
		t.Fatal(err)
	}
	return address.String()
}

func TestModuleClaimAndChallengeMainnetScripts(t *testing.T) {
	const stake int64 = 50_000_000
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	m, refs := moduleMainnetReferences(t)
	controller := strings.Repeat("11", 32)
	key := identity.KeyHash(controller)
	wallet := moduleWalletInput{Address: moduleFixtureAddress(t, common.AddressTypeKeyNone, key, "")}
	claimer, auditor := strings.Repeat("c1", 32), strings.Repeat("a1", 32)
	identityAddr := moduleFixtureAddress(t, common.AddressTypeScriptNone, m.IdentityHash, "")
	keyDatum, err := identity.Encode(identity.Record{
		Controller: controller, Parties: []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}, NotBefore: now - 30*86_400_000, Rights: 3}},
		Lineage: identity.Lineage{Type: "Root"}, Status: identity.Status{Type: "Active"}, Name: "54657374", CreatedAt: now - 30*86_400_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimerRef, auditorRef := strings.Repeat("31", 32)+"#0", strings.Repeat("32", 32)+"#0"
	for _, r := range []struct{ ref, id string }{{claimerRef, claimer}, {auditorRef, auditor}} {
		refs = append(refs, moduleFixtureOutput{Ref: r.ref, Address: identityAddr, Lovelace: "10000000", Datum: hex.EncodeToString(keyDatum), Assets: map[string]string{m.IdentityHash + r.id: "1"}})
	}
	walletInput := moduleFixtureOutput{Ref: strings.Repeat("f0", 32) + "#2", Address: wallet.Address, Lovelace: "100000000"}
	collateral := moduleFixtureOutput{Ref: strings.Repeat("01", 32) + "#0", Address: wallet.Address, Lovelace: "5000000"}
	c := moduleFixtureClient(t, append(slices.Clone(refs), walletInput, collateral), nil)
	hash := strings.Repeat("ab", 32)
	uri := "vector-tx:cu8SkAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	claim, err := buildModuleClaim(t.Context(), c, m, wallet, claimer, hash, uri, "certification", stake, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := builtTransaction(claim.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	claimOut := tx.Outputs()[claim.output]
	claimDatum, err := decodeClaimDatum(claimOut.Datum().Cbor())
	if err != nil || claimDatum.State != "Open" || claimDatum.ClaimHash != hash || claimDatum.ClaimType != "63657274696669636174696f6e" || claimDatum.StakeAmount != stake || claimOut.Amount().Int64() != stake || claim.seed != walletInput.Ref || claimDatum.ChallengeWindow != 69_120_000 || claimDatum.ClaimerDID != claimer {
		t.Fatalf("Unexpected submitted claim: %+v, seed %s, error %v", claimDatum, claim.seed, err)
	}
	if got := moduleInputRefs(tx.ReferenceInputs()); !slices.Equal(got, []string{claimerRef, m.CrossRefs, m.Params, m.Claim.Ref}) {
		t.Fatalf("Claim reference inputs: %v", got)
	}
	moduleCheckFee(t, tx, len(refs[0].Script)/2)

	// Use a claim at a script address with a stake part. Keep its value and
	// address on the continuing output. The single wallet output also gives
	// collateral, while the earlier claim input names the challenge token.
	staked := moduleFixtureAddress(t, common.AddressTypeScriptKey, m.Claim.Hash, key)
	claimInput := moduleFixtureOutput{Ref: strings.Repeat("cc", 32) + "#0", Address: staked, Lovelace: "50000000", Datum: hex.EncodeToString(claimOut.Datum().Cbor()), Assets: map[string]string{m.Claim.Hash + claim.token: "1"}}
	c = moduleFixtureClient(t, append(slices.Clone(refs), walletInput, claimInput), nil)
	challenge, err := buildModuleChallenge(t.Context(), c, m, wallet, auditor, moduleClaimName{ref: claimInput.Ref}, hash, "https://example.org/evidence", stake, m.Protocol.ResolutionDeadline, now)
	if err != nil {
		t.Fatal(err)
	}
	tx, err = builtTransaction(challenge.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	outputs := tx.Outputs()
	continued, err := decodeClaimDatum(outputs[challenge.claimOutput].Datum().Cbor())
	if err != nil {
		t.Fatal(err)
	}
	claimDatum.State = "Challenged"
	if continued != claimDatum || outputs[challenge.claimOutput].Address().String() != staked || outputs[challenge.claimOutput].Amount().Int64() != stake {
		t.Fatalf("Continuing claim changed its address, value or datum: %+v", continued)
	}
	opened, err := decodeChallengeDatum(outputs[challenge.output].Datum().Cbor())
	if err != nil || opened.State.Type != "PendingOracle" || opened.ClaimToken != claim.token || opened.ClaimRef != claimInput.Ref || opened.AuditorDID != auditor || len(opened.EligibleJurors) != 0 || opened.StakeAmount != stake || challenge.seed != claimInput.Ref {
		t.Fatalf("Unexpected challenge: %+v, seed %s, error %v", opened, challenge.seed, err)
	}
	if got := moduleInputRefs(tx.ReferenceInputs()); !slices.Equal(got, []string{auditorRef, m.CrossRefs, m.Params, m.Claim.Ref, m.Challenge.Ref}) {
		t.Fatalf("Challenge reference inputs: %v", got)
	}
	if got := moduleInputRefs(tx.Collateral()); !slices.Equal(got, []string{walletInput.Ref}) {
		t.Fatalf("Challenge collateral: %v", got)
	}
	moduleCheckFee(t, tx, (len(refs[0].Script)+len(refs[1].Script))/2)
}

func moduleInputRefs(inputs []common.TransactionInput) []string {
	refs := make([]string, 0, len(inputs))
	for _, in := range inputs {
		refs = append(refs, fmt.Sprintf("%s#%d", in.Id(), in.Index()))
	}
	slices.Sort(refs)
	return refs
}

func TestModuleWithdrawalMainnetFixture(t *testing.T) {
	m, refs := moduleMainnetReferences(t)
	var fixture struct {
		Claim  moduleFixtureOutput
		Wallet []moduleFixtureOutput
		Tx     struct {
			InvalidBefore                            string
			Inputs, ReferenceInputs, RequiredSigners []string
			Minted                                   map[string]string
			Outputs                                  []moduleFixtureOutput
			Redeemers                                []struct{ DataHash string }
		}
	}
	moduleFixture(t, "module1-withdrawal-mainnet.json", &fixture)
	c := moduleFixtureClient(t, append(append(refs, fixture.Claim), fixture.Wallet...), nil)
	slot, err := strconv.ParseInt(fixture.Tx.InvalidBefore, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	wallet := moduleWalletInput{Address: fixture.Wallet[0].Address}
	b, err := buildModuleWithdrawal(t.Context(), c, m, wallet, moduleClaimName{ref: fixture.Claim.Ref}, moduleSlotZero+(slot+60)*1000)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := builtTransaction(b.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	if tx.ValidityIntervalStart() != uint64(slot) || !slices.Equal(moduleInputRefs(tx.Inputs()), fixture.Tx.Inputs) || !slices.Equal(moduleInputRefs(tx.ReferenceInputs()), fixture.Tx.ReferenceInputs) {
		t.Fatalf("Withdrawal differs from the fixture: spending %v, reading %v, starting at slot %d", moduleInputRefs(tx.Inputs()), moduleInputRefs(tx.ReferenceInputs()), tx.ValidityIntervalStart())
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(m.Claim.Hash)); err != nil {
		t.Fatal(err)
	}
	name, err := hex.DecodeString(b.claim.token)
	if err != nil {
		t.Fatal(err)
	}
	if minted := tx.Body.AssetMint().Asset(policy, name).String(); minted != "-1" || minted != fixture.Tx.Minted[m.Claim.Hash+b.claim.token] {
		t.Fatalf("Wrong burn: %s %s", b.claim.token, minted)
	}
	if tx.WitnessSet.WsRedeemers.Len() != 2 {
		t.Fatalf("Expected one spending redeemer and one minting redeemer")
	}
	for key, r := range tx.WitnessSet.WsRedeemers.Iter() {
		if key.Index != 0 || (key.Tag != common.RedeemerTagSpend && key.Tag != common.RedeemerTagMint) || documentHash(r.Data.Cbor()) != fixture.Tx.Redeemers[0].DataHash {
			t.Fatalf("Wrong withdrawal redeemer: %v %x", key, r.Data.Cbor())
		}
	}
	if out := tx.Outputs(); len(out) != 2 || out[0].Address().String() != wallet.Address || out[0].Amount().String() != fixture.Tx.Outputs[0].Lovelace || out[0].Assets() != nil || out[0].Datum() != nil {
		t.Fatalf("Wrong payout: output 0 must be exactly the stake at the wallet")
	}
	if signers := tx.RequiredSigners(); len(signers) != 1 || signers[0].String() != fixture.Tx.RequiredSigners[0] {
		t.Fatalf("Wrong withdrawal signer: %v", signers)
	}
	moduleCheckFee(t, tx, len(refs[0].Script)/2)
}
