package marketplace

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/fxamacker/cbor/v2"
)

const spendZeroMS = 1_756_485_600_000

func TestMarketplaceSpendCBOR(t *testing.T) {
	identityRefTx, recordTx := strings.Repeat("e0", 32), strings.Repeat("e1", 32)
	agent := bytes.Repeat([]byte{0xae}, 32)
	agentID := hex.EncodeToString(agent)
	env := map[string]string{
		"VECTOR_IDENTITY_LEGACY_ROOT":     strings.Repeat("11", 32),
		"VECTOR_IDENTITY_CONFIG_SEED":     strings.Repeat("5d", 32) + "#2",
		"VECTOR_IDENTITY_ESCROW_REF_UTXO": identityRefTx + "#0",
	}
	d, err := deployment.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	legacyScript := escrowPublicHex(t, "escrow-script.fixture.ts", "ESCROW_SCRIPT_CBOR")
	open := escrowPublicHex(t, "marketplace.fixture.ts", "ESCROW_OPEN_DATUM_HEX")
	buyer := escrowFixtureAddress(t, common.AddressTypeKeyNone, fixtureBuyerHash, "")
	supplier := escrowFixtureAddress(t, common.AddressTypeKeyNone, fixtureSupplierHash, "")
	other := escrowFixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("a9", 28), "")
	zero := escrowFixtureAddress(t, common.AddressTypeKeyNone, strings.Repeat("00", 28), "")
	vaultKey, _ := hex.DecodeString(d.VaultHash)
	noRefund := escrowFixtureConstr(1)
	scriptAddr := escrowFixtureConstr(1, vaultKey)
	makeRefund := func(stake cbor.Tag, datum cbor.Tag) cbor.Tag {
		return escrowFixtureConstr(0, escrowFixtureConstr(0, escrowFixtureConstr(0, scriptAddr, stake), datum))
	}
	// Check the exact inline bytes, not just the decoded value. At today's
	// protocol cost this output needs more than the escrow's lovelace.
	large := make([]any, 51)
	large[0] = cbor.RawMessage{0x1b, 0, 0, 0, 0, 0, 0, 0, 1}
	for i := 1; i < len(large); i++ {
		large[i] = int64(math.MaxInt64)
	}
	inline, err := cbor.Marshal(large)
	if err != nil {
		t.Fatal(err)
	}
	vaultRefund := makeRefund(escrowFixtureConstr(1), escrowFixtureConstr(0, cbor.RawMessage(inline)))
	pointerRefund := makeRefund(escrowFixtureConstr(0, escrowFixtureConstr(1, 10, 1, 0)), escrowFixtureConstr(1))
	params := spendFixtureParams(t)
	policy := common.NewBlake2b224(bytes.Repeat([]byte{0x91}, 28))
	token := []byte("funds")
	reclaimAt, releaseAt := int64(1_786_530_305_000), int64(1_786_530_635_000)

	for _, tc := range []struct {
		name, wallet, to, role string
		kind                   spendKind
		refund                 cbor.Tag
		identity               bool
		state, minutes         int
		now, from, until       int64
		tokenAmount            uint64
	}{
		{"legacy reclaim", buyer, buyer, "buyer", spendReclaim, noRefund, false, escrowOpen, 0, reclaimAt, reclaimAt, reclaimAt + 600_000, 0},
		{"public reclaim with inline refund", other, d.VaultAddress, "", spendReclaim, vaultRefund, true, escrowOpen, 0, reclaimAt, reclaimAt, reclaimAt + 600_000, math.MaxUint64},
		{"release ignores the pointer refund", supplier, supplier, "supplier", spendRelease, pointerRefund, true, escrowSubmitted, 59, releaseAt, releaseAt, releaseAt + 59*60_000, 5},
		{"refund when invalid_from equals submitted_at", other, buyer, "", spendRefundRevoked, noRefund, true, escrowSubmitted, 59, releaseAt, releaseAt - 60_000, releaseAt + 59*60_000, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, hash, reference, script := fixtureLegacyAddress, legacyEscrowHash, legacyEscrowReference, legacyScript
			var deployed *deployment.Deployment
			var id []byte
			if tc.identity {
				deployed, id = d, agent
				addr, hash, reference, script = d.EscrowAddress, d.EscrowHash, d.EscrowRef, d.EscrowScript
			}
			rootTx, liveTx := fixturePostTx, fixturePostTx
			root := escrowFixtureDatum(t, open, escrowOpen, id, tc.refund)
			world := escrowFixtureWorld{root: escrowFixtureRow(rootTx, addr, root, false)}
			live := root
			if tc.state == escrowSubmitted {
				claimTx := strings.Repeat("d2", 32)
				liveTx = strings.Repeat("d3", 32)
				live = escrowFixtureDatum(t, open, escrowSubmitted, id, tc.refund)
				world.root["is_spent"] = true
				world.candidates = []map[string]any{escrowFixtureRow(liveTx, addr, live, false)}
				world.txs = map[string]any{
					claimTx: escrowFixtureTx(claimTx, rootTx, 0, addr, hash),
					liveTx:  escrowFixtureTx(liveTx, claimTx, 0, addr, hash),
				}
			}
			refTx, _, _ := strings.Cut(reference, "#")
			ref := escrowFixtureNode(refTx, zero, nil, 10_000_000)
			ref["script"] = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(script)}
			held := escrowFixtureNode(liveTx, addr, live, fixtureEscrowValue)
			if tc.tokenAmount != 0 {
				held["value"] = spendFixtureValue(fixtureEscrowValue, policy.String(), hex.EncodeToString(token), tc.tokenAmount)
			}
			world.node = []map[string]any{held, ref,
				escrowFixtureNode(strings.Repeat("f1", 32), tc.wallet, nil, 25_000_000),
				escrowFixtureNode(strings.Repeat("f2", 32), tc.wallet, nil, 5_000_000),
			}
			references := []string{reference}
			var record string
			if tc.kind == spendRefundRevoked {
				submitted := int64(fixtureSubmittedAt)
				raw, err := identity.Encode(identity.Record{
					Controller: strings.Repeat("1c", 32), Lineage: identity.Lineage{Type: "Root"}, CreatedAt: submitted - 60_000,
					Status: identity.Status{Type: "Revoked", By: identity.Signer{Type: "ControllerSet"}, At: submitted + 1_000, InvalidFrom: &submitted},
				})
				if err != nil {
					t.Fatal(err)
				}
				u := escrowFixtureNode(recordTx, d.IdentityAddress, raw, 10_000_000)
				u["value"] = spendFixtureValue(10_000_000, d.IdentityHash, agentID, 1)
				world.node = append(world.node, u)
				record = recordTx
				references = append(references, recordTx+"#0")
			}
			client, evaluations := spendFixtureClient(world, params, record)
			text, err := buildMarketplaceSpend(t.Context(), client, deployed, spendArgs{
				Change: tc.wallet, Ref: " " + strings.ToUpper(rootTx) + "#0 ", Minutes: tc.minutes,
			}, tc.kind, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if (*evaluations != 0) == tc.identity {
				t.Fatalf("Wrong evaluator: %d requests to the node", *evaluations)
			}
			tx, facts := readSpendFixtureBuild(t, text)
			body := &tx.Body
			if body.ValidityIntervalStart() != uint64((tc.from-spendZeroMS)/1000) || body.TTL() != uint64((tc.until-spendZeroMS)/1000) {
				t.Fatalf("Wrong slots: %d to %d", body.ValidityIntervalStart(), body.TTL())
			}
			ins := body.Inputs()
			r := tx.WitnessSet.WsRedeemers
			if r.Len() != 1 || body.Fee().Int64() < minFee || len(body.Collateral()) == 0 {
				t.Fatal("Missing spend redeemer, fee, or collateral")
			}
			for k, v := range r.Iter() {
				if k.Tag != common.RedeemerTagSpend || int(k.Index) >= len(ins) || ins[k.Index].Id().String() != liveTx ||
					!bytes.Equal(v.Data.Cbor(), []byte{0xd8, 121 + byte(tc.kind), 0x80}) || v.ExUnits.Memory <= 0 || v.ExUnits.Steps <= 0 {
					t.Fatalf("Wrong spend or redeemer: %v, %x", k, v.Data.Cbor())
				}
			}
			refs := body.ReferenceInputs()
			if len(refs) != len(references) {
				t.Fatalf("Wrong references: %v", refs)
			}
			for _, u := range refs {
				if !slices.Contains(references, fmt.Sprintf("%s#%d", u.Id(), u.Index())) {
					t.Fatalf("Unexpected reference: %v", u)
				}
			}
			key, err := ledger.KeyHash(tc.wallet)
			if err != nil {
				t.Fatal(err)
			}
			roles := []string{ledger.WalletRole}
			required := body.RequiredSigners()
			if tc.role != "" {
				roles = append([]string{tc.role}, roles...)
				if len(required) != 1 || required[0].String() != key {
					t.Fatalf("Wrong required signer: %v", required)
				}
			} else if len(required) != 0 {
				t.Fatalf("Public refund needs no Plutus signers: %v", required)
			}
			if facts.Hash != tx.Hash().String() || facts.Ref != rootTx+"#0" || len(facts.Signers) != 1 ||
				facts.Signers[0].KeyHash != key || !slices.Equal(facts.Signers[0].Roles, roles) {
				t.Fatalf("Wrong signer hand-off: %+v", facts)
			}
			out := body.Outputs()[0]
			if out.Address().String() != tc.to {
				t.Fatalf("Payout went to %s, not %s", out.Address(), tc.to)
			}
			if tc.kind == spendRelease {
				var change uint64
				for _, u := range body.Outputs()[1:] {
					if assets := u.Assets(); u.Address().String() == tc.to && assets != nil {
						if qty := assets.Asset(policy, token); qty != nil {
							change += qty.Uint64()
						}
					}
				}
				if facts.Supplier != "2200000" || out.Amount().Int64() != 2_200_000 || change != tc.tokenAmount {
					t.Fatal("Release must pay the supplier the due amount and return the token as change")
				}
			} else if facts.Buyer != out.Amount().String() || facts.BuyerAddress != tc.to {
				t.Fatalf("Refund differs from the signing text: %+v", facts)
			}
			if tc.kind == spendReclaim && tc.identity {
				if !facts.FullRefund || out.Amount().Int64() <= fixtureEscrowValue || out.Datum() == nil ||
					!bytes.Equal(out.Datum().Cbor(), inline) || !strings.Contains(text, "raised to the ledger minimum of the refund output") {
					t.Fatal("Reclaim must copy the original inline datum and disclose the raised minimum")
				}
			} else if tc.kind == spendReclaim && (facts.FullRefund || out.Amount().Int64() != 2_200_000) {
				t.Fatal("Reclaim without a refund address must return payment and both bonds")
			} else if out.Datum() != nil {
				t.Fatal("Unexpected payout datum")
			}
			if tc.kind == spendRefundRevoked && (facts.RecordStatus != "Revoked" || out.Amount().Int64() != fixtureEscrowValue) {
				t.Fatal("RefundRevoked must report the record status and return all lovelace")
			}
			if tc.kind != spendRelease && tc.tokenAmount != 0 {
				assets := out.Assets()
				if assets == nil || assets.Asset(policy, token) == nil || assets.Asset(policy, token).Uint64() != tc.tokenAmount {
					t.Fatal("Full refund lost a native asset")
				}
			}
		})
	}
}

func TestMarketplaceSpendRefusalEdges(t *testing.T) {
	const deadline = int64(1_786_530_304_000)
	var to common.Address
	e := Escrow{Buyer: fixtureBuyerHash, Supplier: fixtureSupplierHash, DeliverBy: deadline, State: "Open"}
	if _, err := planReclaim(&e, fixtureSupplierHash, to, deadline+1_000); err == nil || !strings.Contains(err.Error(), "the buyer key signs") {
		t.Fatalf("A Reclaim without a refund address must require the buyer key: %v", err)
	}
	if _, err := planReclaim(&e, fixtureBuyerHash, to, deadline+999); err == nil || !strings.Contains(err.Error(), "Reclaim opens at") {
		t.Fatalf("Reclaim must wait for the next whole second: %v", err)
	}
	e.State, e.SubmittedAt, e.HasSubmittedAt = "Submitted", deadline, true
	if _, err := planRelease(&e, fixtureSupplierHash, to, deadline+acceptWindow+999, 1); err == nil || !strings.Contains(err.Error(), "Release opens at") {
		t.Fatalf("Release must wait for a slot after the Accept window: %v", err)
	}
	late := deadline + 1
	for _, tc := range []struct {
		status identity.Status
		why    string
	}{
		{identity.Status{Type: "Retired"}, "record is Retired"},
		{identity.Status{Type: "Revoked"}, "Revoked without invalid_from"},
		{identity.Status{Type: "Revoked", InvalidFrom: &late}, "before the revocation took effect"},
	} {
		if why := refundRevokedReason(&e, tc.status); !strings.Contains(why, tc.why) {
			t.Fatalf("Submitted escrow with record %+v: %q, want %q", tc.status, why, tc.why)
		}
	}
}

type spendFixtureFacts struct {
	Hash         string         `json:"tx_hash"`
	Ref          string         `json:"escrow_ref"`
	Buyer        string         `json:"buyer_lovelace"`
	BuyerAddress string         `json:"buyer_address"`
	Supplier     string         `json:"supplier_lovelace"`
	FullRefund   bool           `json:"full_refund"`
	RecordStatus string         `json:"record_status"`
	Signers      ledger.Signers `json:"required_signers"`
}

func readSpendFixtureBuild(t *testing.T, text string) (*conway.ConwayTransaction, spendFixtureFacts) {
	t.Helper()
	_, after, _ := strings.Cut(text, "**Unsigned TX CBOR:**\n```\n")
	encoded, _, _ := strings.Cut(after, "\n```")
	wire, err := hex.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		t.Fatal(err)
	}
	_, after, _ = strings.Cut(text, "```json\n")
	block, _, _ := strings.Cut(after, "\n```")
	var facts spendFixtureFacts
	if err := json.Unmarshal([]byte(block), &facts); err != nil {
		t.Fatal(err)
	}
	return tx, facts
}

func spendFixtureValue(lovelace int64, policy, token string, amount uint64) map[string]any {
	return map[string]any{"ada": map[string]int64{"lovelace": lovelace}, policy: map[string]json.Number{token: json.Number(strconv.FormatUint(amount, 10))}}
}

func spendFixtureParams(t *testing.T) map[string]any {
	t.Helper()
	file, err := os.ReadFile("../../../packages/builder/test/fixtures/protocol-params.fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Models map[string][]int64 `json:"costModels"`
	}
	if err := json.Unmarshal(file, &p); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"version": map[string]int{"major": 10}, "minFeeCoefficient": 45, "minFeeConstant": 156253,
		"maxTransactionSize": 16384, "maxValueSize": 5000, "stakeCredentialDeposit": 500_000_000, "stakePoolDeposit": 5_000_000_000_000,
		"minUtxoDepositCoefficient": 4310, "maxCollateralInputs": 3, "collateralPercentage": 150,
		"scriptExecutionPrices":           map[string]string{"memory": "577/10000", "cpu": "721/10000000"},
		"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
		"plutusCostModels":                p.Models,
	}
}

func spendFixtureClient(world escrowFixtureWorld, params map[string]any, record string) (*provider.Client, *int) {
	c := world.client()
	var evaluations int
	c.HTTP.Transport = escrowFixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/v1/asset_utxos" {
			return spendFixtureReply([]map[string]any{{"tx_hash": record, "tx_index": 0}})
		}
		if req.URL.Path != "/node" {
			return world.reply(req)
		}
		var rpc struct {
			Method string
			Params struct {
				Addresses        []string
				Transaction      struct{ CBOR string }
				OutputReferences []struct {
					Transaction struct{ ID string }
					Index       int
				}
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
			return nil, err
		}
		var result any
		switch rpc.Method {
		case "queryNetwork/startTime":
			result = time.UnixMilli(spendZeroMS).UTC().Format(time.RFC3339)
		case "queryLedgerState/protocolParameters":
			result = params
		case "queryLedgerState/utxo":
			rows := []map[string]any{}
			for _, u := range world.node {
				if slices.Contains(rpc.Params.Addresses, u["address"].(string)) || slices.ContainsFunc(rpc.Params.OutputReferences, func(r struct {
					Transaction struct{ ID string }
					Index       int
				}) bool {
					return r.Transaction.ID == u["transaction"].(map[string]string)["id"] && r.Index == u["index"].(int)
				}) {
					rows = append(rows, u)
				}
			}
			result = rows
		case "evaluateTransaction":
			evaluations++
			wire, err := hex.DecodeString(rpc.Params.Transaction.CBOR)
			if err != nil {
				return nil, err
			}
			tx, err := conway.NewConwayTransactionFromCbor(wire)
			if err != nil {
				return nil, err
			}
			var refs []string
			for _, u := range append(tx.Body.Inputs(), tx.Body.ReferenceInputs()...) {
				refs = append(refs, fmt.Sprintf("%s#%d", u.Id(), u.Index()))
			}
			utxos, err := c.ByRef(req.Context(), refs)
			if err != nil {
				return nil, err
			}
			p, err := c.Parameters(req.Context())
			if err != nil {
				return nil, err
			}
			units, err := ledger.Evaluate(req.Context(), wire, utxos, p, spendZeroMS)
			if err != nil {
				return nil, err
			}
			rows := make([]map[string]any, 0, len(units))
			for k, v := range units {
				rows = append(rows, map[string]any{
					"validator": map[string]any{"purpose": "spend", "index": k.Index},
					"budget":    map[string]int64{"memory": v.Memory, "cpu": v.Steps},
				})
			}
			result = rows
		default:
			return nil, fmt.Errorf("unexpected fixture RPC: %s", rpc.Method)
		}
		return spendFixtureReply(map[string]any{"jsonrpc": "2.0", "result": result})
	})
	return c, &evaluations
}

func spendFixtureReply(result any) (*http.Response, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func TestMarketplaceEscrowKoiosFailure(t *testing.T) {
	open := escrowPublicHex(t, "marketplace.fixture.ts", "ESCROW_OPEN_DATUM_HEX")
	claimed := escrowFixtureDatum(t, open, escrowClaimed, nil, nil)
	world := escrowFixtureWorld{
		root:       escrowFixtureRow(fixturePostTx, fixtureLegacyAddress, open, true),
		candidates: []map[string]any{escrowFixtureRow(strings.Repeat("d4", 32), fixtureLegacyAddress, claimed, false)},
	}
	ref := fixturePostTx + "#0"
	for _, route := range []string{"utxo_info", "credential_utxos", "tx_info"} {
		t.Run(route, func(t *testing.T) {
			c := world.client()
			c.HTTP.Transport = escrowFixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/v1/"+route {
					return &http.Response{
						StatusCode: http.StatusBadGateway,
						Body:       io.NopCloser(strings.NewReader("Private upstream details")),
					}, nil
				}
				return world.reply(req)
			})
			_, err := Resolve(t.Context(), c, nil, ref)
			want := fmt.Sprintf("Could not read escrow %s: Koios %s answered 502", ref, route)
			if err == nil || err.Error() != want {
				t.Fatalf("Resolve error = %v; want %q", err, want)
			}
		})
	}
}
