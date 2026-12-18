package reputation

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
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

func TestStakeCBOR(t *testing.T) {
	fixture := readFixture(t, "reputation-golden.fixture.ts")
	captured := fixtureHex(t, fixture, "export const LIVE_STAKE_UTXO:", "datum: '")
	datum, err := decodeStakeDatum(captured)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hex.EncodeToString(tokenName(datum.agent)), "7273746b5f1b98065ee43002664ff55bc12bba527c45b233b80cd7a4517e1581"; got != want {
		t.Fatalf("Stake token = %q, want %q", got, want)
	}
	payment, err := stakePayment(datum, datum.amount, tokenName(datum.agent))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payment.Datum.Cbor(), captured) {
		t.Fatalf("Stake datum differs from the chain: %x", payment.Datum.Cbor())
	}
}

// Run the actual published validator for the mint and each spend, with the
// parameters and reference output from the TypeScript chain capture.
func TestStakeLifecycle(t *testing.T) {
	world, d := reputationWorld(t)
	client := world.client(t)
	id := strings.Repeat("a4", 32)
	controllerKey := strings.Repeat("42", 32)
	controller := identity.KeyHash(controllerKey)
	openingOwnerKey := strings.Repeat("43", 32)
	openingOwner := identity.KeyHash(openingOwnerKey)
	ownerKey := strings.Repeat("44", 32)
	owner := identity.KeyHash(ownerKey)
	authOnlyKey := strings.Repeat("45", 32)
	authOnly := identity.KeyHash(authOnlyKey)
	walletKey := strings.Repeat("47", 28)
	wallet := fixtureAddress(t, common.AddressTypeKeyNone, walletKey)
	collateralRef := strings.Repeat("f2", 32) + "#0"
	world.add(strings.Repeat("f1", 32), 0, wallet, 100_000_000, "", "", "")
	world.add(strings.Repeat("f2", 32), 0, wallet, 5_000_000, "", "", "")
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	record := identity.Record{
		Controller: controllerKey, Lineage: identity.Lineage{Type: "Root"}, CreatedAt: now - 30*86_400_000,
		Parties:      []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "KeyHash", Hash: controller}, Rights: 7}},
		Keys:         []identity.Key{{KeyType: "Ed25519", Key: openingOwnerKey, Purposes: 8}, {KeyType: "Ed25519", Key: ownerKey, Purposes: 8}, {KeyType: "Ed25519", Key: authOnlyKey, Purposes: 1}},
		Capabilities: []string{hex.EncodeToString([]byte("cap.a")), hex.EncodeToString([]byte("cap.b"))},
		Status:       identity.Status{Type: "Active"},
	}
	putRecord := func(hash string, record identity.Record) {
		t.Helper()
		raw, err := identity.Encode(record)
		if err != nil {
			t.Fatal(err)
		}
		world.add(hash, 0, d.IdentityAddress, 10_000_000, identityPolicy, id, hex.EncodeToString(raw))
	}
	recordTx := strings.Repeat("73", 32)
	putRecord(recordTx, record)
	build := func(a buildRequest, now int64, exit bool) *builder {
		t.Helper()
		b, err := newBuilder(t.Context(), client, d, a, now, exit)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	args := buildRequest{ChangeAddress: wallet, DID: "did:vector:" + id, Capabilities: []string{"cap.a"}}
	t.Run("opening collateral", func(t *testing.T) {
		args := args
		args.Owner = &openingOwner
		openFrom := func(address string) (string, error) {
			args.ChangeAddress = address
			b, err := newBuilder(t.Context(), client, d, args, now, false)
			if err != nil {
				return "", err
			}
			return b.open(args)
		}

		noCollateral := fixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("48", 28))
		world.add(strings.Repeat("f3", 32), 0, noCollateral, 4_000_000, "", "", "")
		world.add(strings.Repeat("f4", 32), 0, noCollateral, 400_000_000, refsPolicy, refsName, "")
		_, err := openFrom(noCollateral)
		wantRefusal(t, err, "Collateral required")

		single := fixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("49", 28))
		pure := strings.Repeat("f5", 32)
		world.add(pure, 0, single, 40_000_000, "", "", "")
		text, err := openFrom(single)
		tx, facts := builtStake(t, text, err)
		if len(tx.Inputs()) != 1 || inputRef(tx.Inputs()[0]) != pure+"#0" || facts.Kept {
			t.Fatalf("The opening must be able to spend the sole pure output: %+v", facts)
		}

		mixed := fixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("4a", 28))
		spend := strings.Repeat("f6", 32)
		world.add(spend, 0, mixed, 5_500_000, "", "", "")
		world.add(strings.Repeat("f7", 32), 0, mixed, 8_000_000, "", "", "")
		text, err = openFrom(mixed)
		tx, facts = builtStake(t, text, err)
		if !facts.Kept || len(tx.Inputs()) != 1 || inputRef(tx.Inputs()[0]) != spend+"#0" {
			t.Fatal("the opening must reserve the 8 AP3X input, not the one with an unusable collateral return")
		}
	})

	args.Owner = &authOnly
	_, err := build(args, now, false).open(args)
	wantRefusal(t, err, "not a declared key")

	args.Owner = &openingOwner
	text, err := build(args, now, false).open(args)
	opening, first := builtStake(t, text, err)
	if first.Opening != first.Hash+"#0" || !first.Kept || opening.WitnessSet.WsRedeemers.Len() != 0 || len(opening.ReferenceInputs()) != 0 || len(opening.RequiredSigners()) != 0 {
		t.Fatalf("Opening used a script or did not report its output and reserved collateral: %+v", first)
	}
	if slices.ContainsFunc(opening.Inputs(), func(in common.TransactionInput) bool { return inputRef(in) == collateralRef }) {
		t.Fatal("The opening spent the reserved 5 AP3X")
	}
	checkStakeOutput(t, opening, id, openingOwner, seedStakeID, 2_000_000, 2_000_000, now, record.Capabilities[:1], false)
	world.apply(t, opening, first.Hash)
	_, err = build(args, now, false).open(args)
	wantRefusal(t, err, first.Opening)

	args.Owner, args.OpeningRef, args.Amount = &owner, first.Opening, new(9.999999)
	now += 60_000
	_, err = build(args, now, false).create(args)
	wantRefusal(t, err, "validate_create_stake rule 4")
	args.Amount = new(15.0)
	text, err = build(args, now, false).create(args)
	created, second := builtStake(t, text, err)
	if second.OpeningOwner != openingOwner || second.Owner != owner || !strings.Contains(text, "Owner differs from the opening output") {
		t.Fatalf("The result did not describe the new stake owner: %+v", second)
	}
	if mint := created.AssetMint(); mint == nil || mint.Asset(policyHash, tokenName(id)) == nil || mint.Asset(policyHash, tokenName(id)).Int64() != 1 {
		t.Fatal("Create did not mint exactly one stake token")
	}
	checkScriptBuild(t, created, first.Opening, recordTx+"#0", "d87980", controller, owner)
	checkStakeOutput(t, created, id, owner, first.Opening, 15_000_000, 15_000_000, second.Until, record.Capabilities[:1], true)
	world.apply(t, created, second.Hash)
	_, err = build(args, now, false).create(args)
	wantRefusal(t, err, "already has a stake")
	// A stake can carry AP3X that its datum does not count as stake.
	world.rows[second.Stake].Value["ada"]["lovelace"] += 1_000_000

	args.StakeRef, args.Amount = &second.Stake, new(2.0)
	text, err = build(args, now, false).change(args, increase)
	increased, third := builtStake(t, text, err)
	checkScriptBuild(t, increased, second.Stake, recordTx+"#0", "d87a80", controller, owner)
	checkStakeOutput(t, increased, id, owner, first.Opening, 17_000_000, 18_000_000, third.Until, record.Capabilities[:1], true)
	world.apply(t, increased, third.Hash)

	args.StakeRef, args.Capabilities = &third.Stake, []string{"cap.b"}
	_, err = build(args, third.Ready-1, false).change(args, updateCapabilities)
	wantRefusal(t, err, "Too early:")
	text, err = build(args, third.Ready, false).change(args, updateCapabilities)
	updated, fourth := builtStake(t, text, err)
	checkScriptBuild(t, updated, third.Stake, recordTx+"#0", "d87c9f9f456361702e62ffff", controller, owner)
	checkStakeOutput(t, updated, id, owner, first.Opening, 17_000_000, 18_000_000, fourth.Until, record.Capabilities[1:], true)
	if int64(updated.ValidityIntervalStart())*1000+vectorStartMS != third.Ready {
		t.Fatal("The update window starts before the cooldown ends")
	}
	world.apply(t, updated, fourth.Hash)

	// The former owner is no longer declared. A revoked record can still
	// exit, but the payout must go to the controller, not the former owner.
	record.Status = identity.Status{Type: "Revoked", By: identity.Signer{Type: "ControllerSet"}, At: fourth.Until}
	record.Keys = nil
	delete(world.rows, recordTx+"#0")
	recordTx = strings.Repeat("74", 32)
	putRecord(recordTx, record)
	args.StakeRef, args.Amount = &fourth.Stake, new(7.000001)
	_, err = build(args, fourth.Ready, false).change(args, increase)
	wantRefusal(t, err, "is Revoked over the validity window")
	_, err = build(args, fourth.Ready, true).change(args, decrease)
	wantRefusal(t, err, "would leave 9.999999 AP3X")
	args.Amount = new(7.0)
	text, err = build(args, fourth.Ready, true).change(args, decrease)
	decreased, last := builtStake(t, text, err)
	checkScriptBuild(t, decreased, fourth.Stake, recordTx+"#0", "d87b9f1a006acfc0ff", controller)
	checkStakeOutput(t, decreased, id, owner, first.Opening, 10_000_000, 11_000_000, last.Until, record.Capabilities[1:], true)
	payout := decreased.Outputs()[1]
	if last.Payee != controller || last.PayeeReason != "controller" || payout.Address().String() != fixtureAddress(t, common.AddressTypeKeyNone, controller) || payout.Amount().Int64() != 7_000_000 {
		t.Fatalf("Wrong exit payout: %+v, %s, %s", last, payout.Address().String(), payout.Amount())
	}
}

func TestStakeReadChecksTokenDatumAndValue(t *testing.T) {
	fixture := readFixture(t, "reputation-golden.fixture.ts")
	raw := fixtureHex(t, fixture, "export const LIVE_STAKE_UTXO:", "datum: '")
	id := "4e1272ee30e5bdf5ad75be55553563a7056ab228295c70ffda988892da4a8fe9"
	hash := "48d4ce7bbd9141a0e5787af08a2cb14aa6c75b64134f874fa64bc8a4155eb6ad"
	row := map[string]any{
		"tx_hash": hash, "tx_index": 0, "address": reputationAddress, "value": "11500000",
		"inline_datum": map[string]string{"bytes": hex.EncodeToString(raw)},
		"asset_list":   []map[string]string{{"policy_id": reputationPolicy, "asset_name": hex.EncodeToString(tokenName(id)), "quantity": "1"}},
	}
	var koiosCalls int
	c := &provider.Client{OgmiosURL: "http://node.test", KoiosURL: "http://koios.test", HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/asset_utxos" {
			koiosCalls++
			return reply([]any{row, row})
		}
		return rpcReply("2025-08-29T16:40:00Z")
	})}}
	tools := map[string]server.Handler{}
	Register(tools, c, nil)
	args, err := json.Marshal(map[string]any{"dids": []string{id, strings.Repeat("11", 32), "did:vector:" + id}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := tools["vector_get_reputation_stake"](t.Context(), args)
	if err != nil || !strings.Contains(text, "11.000000 AP3X counted (11.500000 AP3X in the output)") || koiosCalls != 1 || strings.Count(text, hash+"#0") != 2 {
		t.Fatalf("Unexpected stake text: %v, %s", err, text)
	}
	row["value"] = "not a number"
	text, err = tools["vector_get_reputation_stake"](t.Context(), args)
	if err != nil || !strings.Contains(text, hash+"#0 has no AP3X amount") {
		t.Fatalf("Bad amount did not fail closed: %v, %s", err, text)
	}
}

func wantRefusal(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Fatalf("Wanted a refusal with %q, got %v", text, err)
	}
}

type buildFacts struct {
	Hash         string `json:"tx_hash"`
	Opening      string `json:"opening_ref"`
	Stake        string `json:"stake_ref"`
	Owner        string `json:"owner_key_hash"`
	OpeningOwner string `json:"opening_owner_key_hash"`
	Payee        string `json:"payee_key_hash"`
	PayeeReason  string `json:"payee_reason"`
	Until        int64  `json:"valid_to"`
	Ready        int64  `json:"ready_at"`
	Kept         bool   `json:"collateral_kept"`
}

func builtStake(t *testing.T, text string, err error) (*conway.ConwayTransaction, buildFacts) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	_, cborBlock, _ := strings.Cut(text, "**Unsigned TX CBOR:**\n```\n")
	cbor, _, _ := strings.Cut(cborBlock, "\n```")
	wire, err := hex.DecodeString(cbor)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		t.Fatal(err)
	}
	_, jsonBlock, _ := strings.Cut(text, "```json\n")
	var facts buildFacts
	if data, _, _ := strings.Cut(jsonBlock, "\n```"); json.Unmarshal([]byte(data), &facts) != nil || facts.Hash != tx.Hash().String() {
		t.Fatalf("The result does not describe the unsigned body: %s", jsonBlock)
	}
	return tx, facts
}

func checkStakeOutput(t *testing.T, tx *conway.ConwayTransaction, id, owner, seed string, counted, lovelace, stamp int64, caps []string, minted bool) {
	t.Helper()
	o := tx.Outputs()[0]
	if o.Address().String() != reputationAddress || o.Amount().Int64() != lovelace || o.Datum() == nil {
		t.Fatalf("Wrong stake output amount, address or datum: %s, %s", o.Amount(), o.Address().String())
	}
	d, err := decodeStakeDatum(o.Datum().Cbor())
	if err != nil || d.agent != id || d.owner != owner || d.stakeID != seed || d.amount != counted || d.updated != stamp || !slices.Equal(d.capabilities, caps) {
		t.Fatalf("Wrong output datum: %+v, %v", d, err)
	}
	if minted {
		if a := o.Assets(); a == nil || a.Asset(policyHash, tokenName(id)) == nil || a.Asset(policyHash, tokenName(id)).Int64() != 1 {
			t.Fatal("The stake output does not hold one token")
		}
	} else if o.Assets() != nil {
		t.Fatal("The opening output holds tokens")
	}
}

func checkScriptBuild(t *testing.T, tx *conway.ConwayTransaction, spent, record, redeemer string, signers ...string) {
	t.Helper()
	var actual []string
	for _, hash := range tx.RequiredSigners() {
		actual = append(actual, hash.String())
	}
	slices.Sort(actual)
	slices.Sort(signers)
	if !slices.Equal(actual, signers) {
		t.Fatalf("Wrong required signer set: got %v, want %v", actual, signers)
	}
	refs := []string{scriptRef, paramsFixtureRef + "#0", crossFixtureRef + "#0", record}
	for _, input := range tx.ReferenceInputs() {
		if !slices.Contains(refs, inputRef(input)) {
			t.Fatalf("Unexpected reference input %s", inputRef(input))
		}
	}
	if len(tx.ReferenceInputs()) != len(refs) || len(tx.Body.Collateral()) == 0 {
		t.Fatal("The script transaction is missing reference inputs or collateral")
	}
	spends, mints := 0, 0
	for key, raw := range tx.WitnessSet.WsRedeemers.Iter() {
		if raw.ExUnits.Memory <= 0 || raw.ExUnits.Steps <= 0 {
			t.Fatal("Missing measured execution budget")
		}
		switch key.Tag {
		case common.RedeemerTagSpend:
			spends++
			if int(key.Index) >= len(tx.Inputs()) || inputRef(tx.Inputs()[key.Index]) != spent || hex.EncodeToString(raw.Data.Cbor()) != redeemer {
				t.Fatalf("Wrong spend redeemer: %v, %x", key, raw.Data.Cbor())
			}
		case common.RedeemerTagMint:
			mints++
			if key.Index != 0 || hex.EncodeToString(raw.Data.Cbor()) != "d87980" {
				t.Fatalf("Wrong mint redeemer: %v, %x", key, raw.Data.Cbor())
			}
		}
	}
	if spends != 1 || (redeemer == "d87980" && mints != 1) || (redeemer != "d87980" && mints != 0) {
		t.Fatalf("Wrong redeemer count: %d spend, %d mint", spends, mints)
	}
}

const paramsFixtureRef = "bcd480d70063e2c7be3c9df2447b67a764e180fc73a3cd3481000a62fcd713d3"
const crossFixtureRef = "f194fa5a853e2a775fac5f8091b6d9d412adcfe6c5845512fa3304b00ebc7a44"

type fixtureOutput struct {
	Transaction fixtureTxID                  `json:"transaction"`
	Index       uint32                       `json:"index"`
	Address     string                       `json:"address"`
	Value       map[string]map[string]uint64 `json:"value"`
	Datum       string                       `json:"datum,omitempty"`
	Script      map[string]string            `json:"script,omitempty"`
}

type fixtureTxID struct {
	ID string `json:"id"`
}

type fixtureNode struct {
	rows   map[string]*fixtureOutput
	params map[string]any
}

func reputationWorld(t *testing.T) (*fixtureNode, *deployment.Deployment) {
	t.Helper()
	var protocol struct {
		Models map[string][]int64 `json:"costModels"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "protocol-params.fixture.json")), &protocol); err != nil {
		t.Fatal(err)
	}
	world := &fixtureNode{rows: make(map[string]*fixtureOutput), params: map[string]any{
		"version": map[string]int{"major": 10}, "minFeeCoefficient": 45, "minFeeConstant": 156253,
		"maxTransactionSize": 16384, "maxValueSize": 5000, "stakeCredentialDeposit": 500_000_000, "stakePoolDeposit": 5_000_000_000_000,
		"minUtxoDepositCoefficient": 4310, "maxCollateralInputs": 3, "collateralPercentage": 150,
		"scriptExecutionPrices":           map[string]string{"memory": "577/10000", "cpu": "721/10000000"},
		"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
		"plutusCostModels":                protocol.Models,
	}}
	golden := readFixture(t, "reputation-golden.fixture.ts")
	scriptTx, _, _ := strings.Cut(scriptRef, "#")
	script := world.add(scriptTx, 0, fixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("00", 28)), 53_577_610, "", "", "")
	script.Script = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(fixtureHex(t, golden, "export const REPUTATION_SCRIPT_CBOR =", "'"))}
	world.add(paramsFixtureRef, 0, paramsAddress, 3_000_000, paramsPolicy, paramsName, hex.EncodeToString(fixtureHex(t, golden, "export const PARAMS_UTXO:", "datum: '")))
	world.add(crossFixtureRef, 0, paramsAddress, 3_000_000, refsPolicy, refsName, hex.EncodeToString(fixtureHex(t, golden, "export const CROSS_REFS_UTXO:", "datum: '")))
	return world, &deployment.Deployment{IdentityHash: identityPolicy, IdentityAddress: fixtureAddress(t, common.AddressTypeScriptNone, identityPolicy)}
}

func (w *fixtureNode) add(hash string, index uint32, address string, lovelace uint64, policy, asset, datum string) *fixtureOutput {
	out := &fixtureOutput{Transaction: fixtureTxID{hash}, Index: index, Address: address, Datum: datum,
		Value: map[string]map[string]uint64{"ada": {"lovelace": lovelace}}}
	if policy != "" {
		out.Value[policy] = map[string]uint64{asset: 1}
	}
	w.rows[fmt.Sprintf("%s#%d", hash, index)] = out
	return out
}

func (w *fixtureNode) apply(t *testing.T, tx *conway.ConwayTransaction, hash string) {
	t.Helper()
	for _, input := range tx.Inputs() {
		if ref := inputRef(input); w.rows[ref] == nil {
			t.Fatalf("Spent input %s is not in the fixture ledger", ref)
		} else {
			delete(w.rows, ref)
		}
	}
	for i, out := range tx.Outputs() {
		row := w.add(hash, uint32(i), out.Address().String(), out.Amount().Uint64(), "", "", "")
		if datum := out.Datum(); datum != nil {
			row.Datum = hex.EncodeToString(datum.Cbor())
		}
		if assets := out.Assets(); assets != nil {
			for _, policy := range assets.Policies() {
				row.Value[policy.String()] = make(map[string]uint64)
				for _, name := range assets.Assets(policy) {
					row.Value[policy.String()][hex.EncodeToString(name)] = assets.Asset(policy, name).Uint64()
				}
			}
		}
	}
}

func (w *fixtureNode) client(t *testing.T) *provider.Client {
	return &provider.Client{OgmiosURL: "http://node.test", KoiosURL: "http://koios.test", HTTP: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/v1/asset_utxos" {
			return reply([]any{}) // Exercise the node's current token lookup.
		}
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Addresses  []string        `json:"addresses"`
				References []fixtureOutput `json:"outputReferences"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
			return nil, err
		}
		switch rpc.Method {
		case "queryNetwork/startTime":
			return rpcReply("2025-08-29T16:40:00Z")
		case "queryLedgerState/protocolParameters":
			return rpcReply(w.params)
		case "queryLedgerState/utxo":
			outputs := make([]*fixtureOutput, 0)
			for _, ref := range rpc.Params.References {
				if out := w.rows[fmt.Sprintf("%s#%d", ref.Transaction.ID, ref.Index)]; out != nil {
					outputs = append(outputs, out)
				}
			}
			for _, out := range w.rows {
				if slices.Contains(rpc.Params.Addresses, out.Address) {
					outputs = append(outputs, out)
				}
			}
			slices.SortFunc(outputs, func(a, b *fixtureOutput) int { return strings.Compare(a.Transaction.ID, b.Transaction.ID) })
			return rpcReply(outputs)
		default:
			t.Fatalf("Unexpected fixture request %s", rpc.Method)
			return nil, fmt.Errorf("unexpected fixture request")
		}
	})}}
}

func inputRef(input common.TransactionInput) string {
	return fmt.Sprintf("%s#%d", input.Id(), input.Index())
}

func fixtureAddress(t *testing.T, kind uint8, hash string) string {
	t.Helper()
	b, err := hex.DecodeString(hash)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := common.NewAddressFromParts(kind, common.AddressNetworkMainnet, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return addr.String()
}

func readFixture(t *testing.T, file string) string {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/builder/test/fixtures/" + file)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func fixtureHex(t *testing.T, fixture, declaration, field string) []byte {
	t.Helper()
	_, rest, _ := strings.Cut(fixture, declaration)
	_, rest, _ = strings.Cut(rest, field)
	value, _, _ := strings.Cut(rest, "'")
	raw, err := hex.DecodeString(value)
	if err != nil || len(raw) == 0 {
		t.Fatalf("Cannot read fixture CBOR for %s", declaration)
	}
	return raw
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func rpcReply(result any) (*http.Response, error) { return reply(map[string]any{"result": result}) }

func reply(body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
}
