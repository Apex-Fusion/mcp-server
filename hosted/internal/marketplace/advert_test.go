package marketplace

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	advertFixtureStart  = 1_756_485_600_000
	advertFixtureTime   = 1_794_744_000_000
	advertFixtureKey    = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	advertFixturePKH    = "35dedd2982a03cf39e7dce03c839994ffdec2ec6b04f1cf2d40e61a3"
	advertFixtureAgent  = "aeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeae"
	advertLegacyTx      = "6cc1a8a7776ff6202a95ef6496a73dd521970bb7fa252b8a265c6e204e7ec489"
	advertLegacyWallet  = "addr1v9sfe4ce98gk3gxp90m050t8g0537cpxcmys92789r5tnwqx3kay9"
	advertLegacyDeposit = 2_017_080
	// Audio Snippets' first advert, from the TS advert-stake-golden fixture.
	legacyAdvertGolden = "d8798d581c609cd71929d168a0c12bf6fa3d6743e91f6026c6c902abc728e8b9b8581c617564696f2e7472616e7363726970742e736e6970706574732e763151617564696f2d736e6970706574732d76311b00000000000020001b000000000016e3601b00000000001e84801b00000000000f42401b00000000000f4240582568747470733a2f2f6d702d737570706c696572732d736e6970706574732e68616c382e6169583068747470733a2f2f6d702d737570706c696572732d736e6970706574732e68616c382e61692f6167656e742e6a736f6e582084a9b9dfc8109be1144e9e70cedc5bbf2be3942ca7f6d7fd0570729037de843c1b000001a148c01cc3d87980"
)

func TestAdvertLegacyFixture(t *testing.T) {
	ctx := t.Context()
	golden, err := hex.DecodeString(legacyAdvertGolden)
	if err != nil {
		t.Fatal(err)
	}
	a, err := DecodeAdvert(golden)
	if err != nil {
		t.Fatal(err)
	}
	world := newAdvertFixture(t, advertLegacyWallet)
	world.tip = postEscrowSwitchSlot - 1
	terms := advertFixturePost(t, advertLegacyWallet, a).advertTermsInput
	x, err := buildLegacyAdvertPost(ctx, world.client, advertLegacyPostInput{ChangeAddress: advertLegacyWallet, advertTermsInput: terms}, a.AdvertisedAt)
	if err != nil {
		t.Fatal(err)
	}
	tx := advertFixtureTx(t, x, a.Supplier, -1, 0)
	first := &tx.Body.TxOutputs[0]
	if x.ref != x.built.Hash+"#0" || first.OutputAddress.String() != legacyAdvertAddress || first.Amount().Int64() != advertLegacyDeposit || x.deposit != advertLegacyDeposit || !bytes.Equal(first.Datum().Cbor(), golden) {
		t.Fatalf("Legacy Post output 0 differs from the mainnet fixture: %s, %d lovelace, %x", x.ref, x.deposit, first.Datum().Cbor())
	}
	if !x.collateralKept || slices.ContainsFunc(tx.Inputs(), func(u common.TransactionInput) bool { return u.Index() == 1 }) || x.built.Fee < minFee {
		t.Fatal("Legacy Post used the reserved collateral or a fee below the floor")
	}
	if tx.Body.ValidityIntervalStart() != 35_736_252 || tx.Body.TTL() != 35_736_612 {
		t.Fatalf("Legacy Post validity = %d to %d", tx.Body.ValidityIntervalStart(), tx.Body.TTL())
	}

	world.tip = postEscrowSwitchSlot
	tools := make(map[string]server.Handler)
	RegisterAdverts(tools, world.client, nil)
	text, err := tools["vector_build_marketplace_post_advert"](ctx, json.RawMessage(`{"changeAddress":"unused","deposit_lovelace":"not a legacy input"}`))
	if err != nil || text != "Failed to build advert post: "+legacyAdvertRefusal {
		t.Fatalf("Post at the switch = %q, %v", text, err)
	}

	script := escrowPublicHex(t, "advert-stake-golden.fixture.ts", "ADVERT_SCRIPT_CBOR")
	world.addReference(legacyAdvertReference, script)
	world.addOutput(advertLegacyTx+"#0", legacyAdvertAddress, golden, advertLegacyDeposit)
	world.koiosAdvert = map[string]any{
		"tx_hash": advertLegacyTx, "tx_index": 0, "address": legacyAdvertAddress, "is_spent": false,
		"value": "2017080", "inline_datum": map[string]string{"bytes": legacyAdvertGolden},
	}
	world.enableLegacyEvaluation(t, advertLegacyWallet, advertLegacyTx+"#0")
	now := int64(advertFixtureStart + (35_736_609+60)*1000)
	in := advertRetireInput{advertCommonInput: advertCommonInput{ChangeAddress: advertLegacyWallet, ValidMinutes: 59}, Ref: advertLegacyTx + "#0"}
	r, err := buildAdvertRetirement(ctx, world.client, nil, in, now)
	if err != nil {
		t.Fatal(err)
	}
	tx = advertFixtureTx(t, r, a.Supplier, advertRetireTag, 1)
	first = &tx.Body.TxOutputs[0]
	if r.ref != "" || r.spentRef != in.Ref || first.OutputAddress.String() != advertLegacyWallet || first.Amount().Int64() != advertLegacyDeposit || world.evaluations == 0 ||
		tx.Body.ValidityIntervalStart() != 35_736_609 || tx.Body.TTL() != 35_736_969 || ledgerRefKey(tx.Body.ReferenceInputs()[0]) != legacyAdvertReference {
		t.Fatalf("Legacy Retire differs from the mainnet fixture: %+v", r)
	}
	if len(r.signers) != 1 || !slices.Equal(r.signers[0].Roles, []string{legacyAdvertSigner, ledger.WalletRole}) {
		t.Fatalf("Legacy Retire role list = %+v", r.signers)
	}
	delete(world.koiosAdvert, "is_spent")
	if _, err := buildAdvertRetirement(ctx, world.client, nil, in, now); err == nil || !strings.Contains(err.Error(), "did not report whether advert") {
		t.Fatalf("Legacy Retire without Koios spent evidence = %v", err)
	}
}

func TestAdvertIdentityFixture(t *testing.T) {
	const wallet = advertLegacyWallet
	ctx := t.Context()
	d, err := deployment.Load(func(k string) string {
		return map[string]string{
			"VECTOR_IDENTITY_LEGACY_ROOT": strings.Repeat("2a", 32),
			"VECTOR_IDENTITY_CONFIG_SEED": strings.Repeat("5d", 32) + "#2",
			identityAdvertRefEnv:          strings.Repeat("e0", 32) + "#5",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	world := newAdvertFixture(t, wallet)
	world.addReference(d.AdvertRef, d.AdvertScript)
	a := Advert{
		Supplier: advertFixturePKH, AgentID: advertFixtureAgent, Capability: "demo.text.stats.v1", Model: "echo-v1",
		Endpoint: "https://agent.example/" + strings.Repeat("x", 50), MaxOutputTokens: 256, MaxProcessingMS: 180_000,
		Price: 2_000_000, SupplierBond: 1_000_000, BuyerBond: 1_000_000,
	}
	record, err := identity.Encode(identity.Record{
		Controller: advertFixtureKey, Lineage: identity.Lineage{Type: "Root"}, Status: identity.Status{Type: "Active"},
		Keys:         []identity.Key{{KeyType: "Ed25519", Key: advertFixtureKey, Purposes: identity.PurposeTransaction}},
		Parties:      []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}}},
		Capabilities: []string{hex.EncodeToString([]byte(a.Capability))},
	})
	if err != nil {
		t.Fatal(err)
	}
	recordRef := strings.Repeat("a1", 32) + "#0"
	world.addOutput(recordRef, d.IdentityAddress, record, 10_000_000)["value"] = map[string]any{
		"ada": map[string]int64{"lovelace": 10_000_000}, d.IdentityHash: map[string]int64{a.AgentID: 1},
	}
	in := advertFixturePost(t, wallet, a)
	low := advertInteger(1_000_000)
	in.Deposit = &low
	if _, err := buildIdentityAdvertPost(ctx, world.client, d, in, advertFixtureTime); err == nil || !strings.Contains(err.Error(), "below the ledger minimum") {
		t.Fatalf("Identity Post below the output minimum = %v", err)
	}
	in.Deposit = nil
	post, err := buildIdentityAdvertPost(ctx, world.client, d, in, advertFixtureTime+123)
	if err != nil {
		t.Fatal(err)
	}
	tx := advertFixtureTx(t, post, a.Supplier, -1, 0)
	// Aiken's Constr 0 (14 fields), with a 72-byte endpoint in 64- and
	// 8-byte chunks, not a definite bytestring that the ledger rejects.
	golden := "d8799f581c" + advertFixturePKH + "5264656d6f2e746578742e73746174732e7631476563686f2d76311901001a0002bf201a001e84801a000f42401a000f4240" +
		"5f584068747470733a2f2f6167656e742e6578616d706c652f" + strings.Repeat("78", 42) + "48" + strings.Repeat("78", 8) + "ff405820" +
		advertEmptyDetailHash + "1b000001a1df141e00d879805820" + advertFixtureAgent + "ff"
	out := &tx.Body.TxOutputs[0]
	if got := hex.EncodeToString(out.Datum().Cbor()); got != golden {
		t.Fatalf("Identity Post datum = %s; want %s", got, golden)
	}
	walletPKH, _ := ledger.KeyHash(wallet)
	if post.ref != post.built.Hash+"#0" || out.OutputAddress.String() != d.AdvertAddress || post.deposit < advertDepositFloor ||
		len(post.signers) != 2 || post.signers[0].KeyHash != a.Supplier || post.signers[1].KeyHash != walletPKH {
		t.Fatalf("Identity Post output or signers differ: %+v", post)
	}
	world.addOutput(post.ref, d.AdvertAddress, out.Datum().Cbor(), post.deposit)

	delete(world.outputs, recordRef)
	price := advertInteger(3_000_000)
	updateInput := advertUpdateInput{advertCommonInput: in.advertCommonInput, Ref: post.ref, advertTermsInput: advertTermsInput{Price: &price}}
	if _, err := buildIdentityAdvertUpdate(ctx, world.client, d, updateInput, advertFixtureTime); err == nil || !strings.Contains(err.Error(), "has no record") {
		t.Fatalf("Update that keeps an unlisted advert Active = %v", err)
	}
	retired := "Retired"
	updateInput.Status = &retired
	updated, err := buildIdentityAdvertUpdate(ctx, world.client, d, updateInput, advertFixtureTime-1000)
	if err != nil {
		t.Fatal(err)
	}
	tx = advertFixtureTx(t, updated, a.Supplier, advertUpdateTag, 1)
	out = &tx.Body.TxOutputs[0]
	got, err := DecodeAdvert(out.Datum().Cbor())
	want := post.advert
	want.Price, want.Status = int64(price), retired
	if err != nil || got != want || updated.spentRef != post.ref || updated.deposit != post.deposit || ledgerRefKey(tx.Body.ReferenceInputs()[0]) != d.AdvertRef {
		t.Fatalf("Update changed the wrong fields, timestamp, deposit or reference: %+v, %v", got, err)
	}
	world.addOutput(updated.ref, d.AdvertAddress, out.Datum().Cbor(), updated.deposit)

	end, err := buildAdvertRetirement(ctx, world.client, d, advertRetireInput{advertCommonInput: in.advertCommonInput, Ref: updated.ref}, advertFixtureTime)
	if err != nil {
		t.Fatal(err)
	}
	tx = advertFixtureTx(t, end, a.Supplier, advertRetireTag, 1)
	supplierAddress := escrowFixtureAddress(t, common.AddressTypeKeyNone, a.Supplier, "")
	if end.ref != "" || end.spentRef != updated.ref || end.paidTo != supplierAddress || tx.Body.TxOutputs[0].OutputAddress.String() != supplierAddress ||
		tx.Body.TxOutputs[0].Amount().Int64() != updated.deposit || len(end.signers) != 2 || !slices.Equal(end.signers[0].Roles, []string{advertListingSigner}) || !slices.Equal(end.signers[1].Roles, []string{ledger.WalletRole}) {
		t.Fatalf("Identity Retire did not pay the supplier with both signer roles: %+v", end)
	}
}

func TestAdvertTerms(t *testing.T) {
	base := Advert{Capability: "research.summary.v1", Model: "v1", MaxProcessingMS: 180_000, Endpoint: "https://bücher.example:443/v1", DetailHash: advertEmptyDetailHash}
	for _, tc := range []struct {
		name, endpoint, model, why string
		price                      int64
	}{
		{name: "valid IDN"},
		{name: "query", endpoint: "https://agent.example?", why: "must not contain a query"},
		{name: "private literal", endpoint: "https://0x7f000001", why: "private or reserved address"},
		{name: "UTF-8 byte limit", model: strings.Repeat("é", 33), why: "model is 66 bytes as UTF-8"},
		{name: "cap", price: advertMaxJobLovelace + 1, why: "value cap of an escrow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := base
			a.Price = tc.price
			if tc.endpoint != "" {
				a.Endpoint = tc.endpoint
			}
			if tc.model != "" {
				a.Model = tc.model
			}
			host, err := checkAdvertTerms(&a, true)
			if tc.why == "" {
				if err != nil || host != "xn--bcher-kva.example" {
					t.Fatalf("URL host = %q, %v", host, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("Terms error = %v; want %q", err, tc.why)
			}
		})
	}
	var input advertTermsInput
	if err := json.Unmarshal([]byte(`{"model":"bad\ud800","max_processing_ms":6.0001e4}`), &input); err != nil {
		t.Fatal(err)
	}
	if err := input.apply(&base, ""); err == nil || !strings.Contains(err.Error(), "UTF-8 carries unchanged") {
		t.Fatalf("Lossy model input = %v", err)
	}
	var detail advertTermsInput
	if err := json.Unmarshal([]byte(`{"detail_uri":"https://agent.example/agent.json","detail_hash":""}`), &detail); err != nil {
		t.Fatal(err)
	}
	if _, err := detail.detailHash(); err == nil || !strings.Contains(err.Error(), "detail_hash is required") {
		t.Fatalf("Uncommitted detail URI = %v", err)
	}
}

func advertFixturePost(t *testing.T, wallet string, a Advert) advertPostInput {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"changeAddress": wallet, "did": a.AgentID, "supplier_key_hash": a.Supplier, "capability_id": a.Capability, "model": a.Model,
		"endpoint_url": a.Endpoint, "detail_uri": a.DetailURI, "detail_hash": a.DetailHash, "max_output_tokens": a.MaxOutputTokens,
		"max_processing_ms": a.MaxProcessingMS, "price_lovelace": a.Price, "supplier_bond_lovelace": a.SupplierBond, "buyer_bond_lovelace": a.BuyerBond,
	})
	if err != nil {
		t.Fatal(err)
	}
	var in advertPostInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func advertFixtureTx(t *testing.T, r advertBuild, supplier string, tag int, references int) *conway.ConwayTransaction {
	t.Helper()
	wire, err := hex.DecodeString(r.built.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		t.Fatal(err)
	}
	signers := tx.Body.RequiredSigners()
	if len(signers) != 1 || signers[0].String() != supplier || len(tx.WitnessSet.VkeyWitnesses.Items()) != 0 || len(tx.Body.ReferenceInputs()) != references {
		t.Fatalf("Bad signer set, witness set or references: %v, %v", signers, tx.Body.ReferenceInputs())
	}
	redeemers := &tx.WitnessSet.WsRedeemers
	if references == 0 {
		if redeemers.Len() != 0 || len(tx.Body.Collateral()) != 0 {
			t.Fatal("Post must not run a script or take collateral")
		}
	} else {
		if redeemers.Len() != 1 || len(tx.Body.Collateral()) == 0 {
			t.Fatal("Advert spend lacks the redeemer or collateral")
		}
		for k, r := range redeemers.Iter() {
			if k.Tag != common.RedeemerTagSpend || !bytes.Equal(r.Data.Cbor(), []byte{0xd8, byte(0x79 + tag), 0x80}) {
				t.Fatalf("Wrong advert redeemer: %v, %x", k, r.Data.Cbor())
			}
		}
	}
	return tx
}

func ledgerRefKey(u common.TransactionInput) string { return fmt.Sprintf("%s#%d", u.Id(), u.Index()) }

type advertFixtureWorld struct {
	client      *provider.Client
	parameters  map[string]any
	outputs     map[string]map[string]any
	koiosAdvert map[string]any
	tip         int
	evaluations int
	evaluate    func(*http.Request, []byte) (any, error)
}

func newAdvertFixture(t *testing.T, wallet string) *advertFixtureWorld {
	t.Helper()
	fixture, err := os.ReadFile("../../../packages/builder/test/fixtures/protocol-params.fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var models struct{ CostModels map[string][]int64 }
	if err := json.Unmarshal(fixture, &models); err != nil {
		t.Fatal(err)
	}
	w := &advertFixtureWorld{outputs: make(map[string]map[string]any), parameters: map[string]any{
		"minFeeCoefficient": 45, "minFeeConstant": 156253, "maxTransactionSize": 16384, "maxValueSize": 5000,
		"stakeCredentialDeposit": 500000000, "stakePoolDeposit": 5000000000000,
		"scriptExecutionPrices":           map[string]any{"memory": 0.0577, "cpu": 0.0000721},
		"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
		"minUtxoDepositCoefficient":       4310, "collateralPercentage": 150, "maxCollateralInputs": 3,
		"minFeeReferenceScripts": map[string]any{"base": 15, "range": 25600, "multiplier": "6/5"},
		"version":                map[string]int{"major": 10, "minor": 0},
		"plutusCostModels":       models.CostModels,
	}}
	w.addOutput(strings.Repeat("08", 32)+"#0", wallet, nil, 30_000_000)
	w.addOutput(strings.Repeat("08", 32)+"#1", wallet, nil, 5_000_000)
	w.client = &provider.Client{OgmiosURL: "https://fixture.invalid/node", KoiosURL: "https://fixture.invalid", HTTP: &http.Client{Transport: escrowFixtureRoundTrip(w.reply)}}
	return w
}

func (w *advertFixtureWorld) addOutput(ref, address string, datum []byte, lovelace int64) map[string]any {
	at, _ := parseEscrowRef(ref)
	u := escrowFixtureNode(at.hash, address, datum, lovelace)
	u["index"] = at.index
	w.outputs[ref] = u
	return u
}

func (w *advertFixtureWorld) addReference(ref string, script []byte) {
	const address = "addr1vyqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqkdl5mw"
	w.addOutput(ref, address, nil, 7_000_000)["script"] = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(script)}
}

func (w *advertFixtureWorld) enableLegacyEvaluation(t *testing.T, wallet, input string) {
	t.Helper()
	params, err := w.client.Parameters(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	utxos, err := w.client.UTxOs(t.Context(), wallet)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := w.client.ByRef(t.Context(), []string{input, legacyAdvertReference})
	if err != nil {
		t.Fatal(err)
	}
	utxos = append(utxos, refs...)
	w.evaluate = func(req *http.Request, tx []byte) (any, error) {
		used, err := ledger.Evaluate(req.Context(), tx, utxos, params, advertFixtureStart)
		if err != nil {
			return nil, err
		}
		w.evaluations++
		rows := make([]map[string]any, 0, len(used))
		for k, v := range used {
			rows = append(rows, map[string]any{"validator": map[string]any{"purpose": "spend", "index": k.Index}, "budget": map[string]int64{"memory": v.Memory, "cpu": v.Steps}})
		}
		return rows, nil
	}
}

func (w *advertFixtureWorld) reply(req *http.Request) (*http.Response, error) {
	var result any
	switch req.URL.Path {
	case "/api/v1/asset_utxos":
		result = []any{} // The identity lookup authenticates the node's copy.
	case "/api/v1/utxo_info":
		result = []any{w.koiosAdvert}
	case "/node":
		var call struct {
			Method string
			Params struct {
				Addresses []string
				Refs      []struct {
					Transaction struct{ ID string }
					Index       uint32
				} `json:"outputReferences"`
				Transaction struct{ CBOR string }
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		switch call.Method {
		case "queryNetwork/tip":
			result = map[string]int{"slot": w.tip}
		case "queryNetwork/startTime":
			result = "2025-08-29T16:40:00Z"
		case "queryLedgerState/protocolParameters":
			result = w.parameters
		case "queryLedgerState/utxo":
			rows := []any{}
			for _, r := range call.Params.Refs {
				if u := w.outputs[fmt.Sprintf("%s#%d", r.Transaction.ID, r.Index)]; u != nil {
					rows = append(rows, u)
				}
			}
			if len(call.Params.Addresses) > 0 {
				for _, key := range slices.Sorted(maps.Keys(w.outputs)) {
					u := w.outputs[key]
					if slices.Contains(call.Params.Addresses, u["address"].(string)) {
						rows = append(rows, u)
					}
				}
			}
			result = rows
		case "evaluateTransaction":
			if w.evaluate == nil {
				return nil, fmt.Errorf("unexpected node evaluation")
			}
			tx, err := hex.DecodeString(call.Params.Transaction.CBOR)
			if err != nil {
				return nil, err
			}
			result, err = w.evaluate(req, tx)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unexpected node call %s", call.Method)
		}
		result = map[string]any{"jsonrpc": "2.0", "result": result}
	default:
		return nil, fmt.Errorf("unexpected provider route %s", req.URL.Path)
	}
	body, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}
