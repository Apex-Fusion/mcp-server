package vault

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/plutigo/data"
)

const fixtureVaultAddress = "addr1wx752pupgnhlk5q379sa3w6r8uhwxcx6gkryfl9fhqvqj7szd46s8"

func TestVaultLimitsAtPeriodBoundary(t *testing.T) {
	owner := delegation.Delegator{Type: "PrincipalKey", Hash: strings.Repeat("ab", 28)}
	v := datum{kind: liveKind, owner: owner, delegation: strings.Repeat("ac", 32), periodStart: 1_800_000_000_000, spent: big.NewInt(7_000_000)}
	value := delegation.ValueLimit{PerTx: 4_000_000, Total: 10_000_000, PeriodMS: 86_400_000}
	end := v.periodStart + value.PeriodMS
	const window = 120_000
	for _, tc := range []struct {
		name              string
		lo, amount, spent int64
		resets, node      bool
		refusal           string
	}{
		{"exact remaining", end - 1000, 3_000_000, 10_000_000, false, false, ""},
		{"one lovelace over total", end - 1000, 3_000_001, 0, false, false, "above the total limit"},
		{"new period exact per-payment cap", end, 4_000_000, 4_000_000, true, false, ""},
		{"one lovelace over per-payment cap", end, 4_000_001, 0, false, false, "above the per-transaction limit"},
		{"ledger judges the same excess", end, 4_000_001, 4_000_001, true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hi := tc.lo + window
			next, resets, err := paymentVault(v, value, tc.amount, tc.lo, hi, tc.node)
			if tc.refusal != "" {
				var refusal ruleRefusal
				if !errors.As(err, &refusal) || !strings.Contains(string(refusal), tc.refusal) {
					t.Fatalf("Expected %s, got %v", tc.refusal, err)
				}
				return
			}
			start := v.periodStart
			if tc.resets {
				start = hi
			}
			if err != nil || resets != tc.resets || next.periodStart != start || next.spent.Cmp(big.NewInt(tc.spent)) != 0 {
				t.Fatalf("Incorrect continuation: %+v, reset %v, error %v", next, resets, err)
			}
		})
	}
	old := periodAllowance(v, value, end-1000, 6_000_000)
	next := periodAllowance(v, value, end, 3_500_000)
	if !old.running || old.nextMax != 3_000_000 || next.running || next.nextMax != 3_500_000 {
		t.Fatalf("The read must distinguish an active period and the vault's available balance: %+v, %+v", old, next)
	}
	if n, err := openLovelace(1.005); err != nil || n != 1_005_000 {
		t.Fatalf("Decimal opening amount lost a lovelace: %d, %v", n, err)
	}
	if _, err := openLovelace(1.0050001); err == nil {
		t.Fatal("The vault amount must not be rounded to a whole lovelace")
	}
}

type payClockTransport func(*http.Request) (*http.Response, error)

func (f payClockTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestVaultPayWindowAfterWalletAndChainStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			wallet      = "addr1v9sfe4ce98gk3gxp90m050t8g0537cpxcmys92789r5tnwqx3kay9"
			walletDelay = 75 * time.Second
			startDelay  = 2 * time.Second
			period      = 86_400_000
		)
		entered := time.Now().UTC().Truncate(time.Second)
		start := entered.Add(-time.Hour)
		// The lower bound, not the current time or upper bound, starts a new period.
		// The clock reply moves the lower bound from before the boundary to exactly on it.
		end := entered.Add(walletDelay + startDelay - time.Minute).UnixMilli()
		wantUntil := end + 120_000
		vaultTX, advertTX, scriptTX := strings.Repeat("10", 32), strings.Repeat("20", 32), strings.Repeat("30", 32)
		d, err := deployment.Load(func(name string) string {
			return map[string]string{
				"VECTOR_IDENTITY_LEGACY_ROOT":    strings.Repeat("2a", 32),
				"VECTOR_IDENTITY_CONFIG_SEED":    strings.Repeat("5d", 32) + "#2",
				"VECTOR_IDENTITY_VAULT_REF_UTXO": scriptTX + "#0",
			}[name]
		})
		if err != nil {
			t.Fatal(err)
		}
		id, agent := strings.Repeat("dd", 32), strings.Repeat("de", 32)
		public := strings.Repeat("b1", 32)
		owner := delegation.Delegator{Type: "PrincipalKey", Hash: strings.Repeat("ab", 28)}
		hexDatum := func(raw []byte, err error) string {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return hex.EncodeToString(raw)
		}
		live := datum{kind: liveKind, owner: owner, delegation: id, periodStart: end - period, spent: big.NewInt(7_000_000)}
		action := p.Bytes(hex.EncodeToString([]byte(delegation.HireAction)))
		resource := p.Bytes(hex.EncodeToString([]byte(delegation.EscrowResource(d.EscrowHash))))
		limit := p.Constr(0, p.Int(4_000_000), p.Int(10_000_000), p.Int(period))
		grant := hexDatum(p.Encode(p.Constr(0, delegation.DelegatorData(owner), p.Option(nil), p.Bytes(agent), p.Bytes(identity.KeyHash(public)),
			p.List(action), p.List(resource), p.Int(start.UnixMilli()), p.Int(wantUntil+period), p.Int(1), p.Int(0), p.Option(nil), p.Option(limit))))
		record := hexDatum(identity.Encode(identity.Record{
			Controller: public, Status: identity.Status{Type: "Active"}, Lineage: identity.Lineage{Type: "Root"},
			Keys:    []identity.Key{{KeyType: "Ed25519", Key: public, Purposes: identity.PurposeDelegation}},
			Parties: []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}}},
		}))
		advert := hexDatum(marketplace.EncodeAdvert(marketplace.Advert{
			Status: "Active", AgentID: agent, Supplier: strings.Repeat("cd", 28), Capability: "demo.answer.v1", Endpoint: "https://supplier.example",
			DetailHash: strings.Repeat("00", 32), Price: 2_000_000, BuyerBond: 1_000_000, SupplierBond: 1_000_000, MaxProcessingMS: 25_000,
		}))
		row := func(hash, address string, amount int64, wire string) map[string]any {
			out := map[string]any{"txId": hash, "outputIndex": 0, "address": address, "value": map[string]any{"lovelace": amount}}
			if wire != "" {
				out["datum"] = wire
			}
			return out
		}
		vaultOut := row(vaultTX, d.VaultAddress, 20_000_000, hexDatum(live.encode()))
		grantOut := row(strings.Repeat("40", 32), d.DelegationAddress, 3_000_000, grant)
		grantOut["value"].(map[string]any)[d.DelegationHash] = map[string]int{id: 1}
		recordOut := row(strings.Repeat("50", 32), d.IdentityAddress, 10_000_000, record)
		recordOut["value"].(map[string]any)[d.IdentityHash] = map[string]int{agent: 1}
		scriptOut := row(scriptTX, wallet, 30_000_000, "")
		scriptOut["script"] = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(d.VaultScript)}
		addresses := map[string][]any{
			wallet:              {row(strings.Repeat("aa", 32), wallet, 20_000_000, ""), row(strings.Repeat("bb", 32), wallet, 5_000_000, "")},
			d.DelegationAddress: {grantOut}, d.IdentityAddress: {recordOut},
		}
		refs := map[string][]any{
			vaultTX: {vaultOut}, advertTX: {row(advertTX, d.AdvertAddress, 2_000_000, advert)}, scriptTX: {scriptOut},
		}
		raw, err := os.ReadFile("../../../packages/builder/test/fixtures/protocol-params.fixture.json")
		if err != nil {
			t.Fatal(err)
		}
		var fixture struct{ CostModels json.RawMessage }
		if err := json.Unmarshal(raw, &fixture); err != nil {
			t.Fatal(err)
		}
		params := map[string]any{
			"version":           map[string]int{"major": 10, "minor": 0},
			"minFeeCoefficient": 45, "minFeeConstant": 156253, "maxTransactionSize": 16384, "maxValueSize": 5000,
			"stakeCredentialDeposit": 500000000, "stakePoolDeposit": 5000000000000,
			"minUtxoDepositCoefficient": 4310, "collateralPercentage": 150, "maxCollateralInputs": 3,
			"scriptExecutionPrices":           map[string]float64{"memory": 0.0577, "cpu": 0.0000721},
			"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
			"plutusCostModels":                fixture.CostModels,
		}
		transport := payClockTransport(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			if req.URL.Path == "/api/v1/asset_utxos" {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
			}
			var call struct {
				Method string
				Params struct {
					Addresses []string
					Refs      []struct{ Transaction struct{ ID string } } `json:"outputReferences"`
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
				return nil, err
			}
			var result any
			switch call.Method {
			case "queryLedgerState/protocolParameters":
				result = params
			case "queryNetwork/startTime":
				time.Sleep(startDelay)
				result = start.Format(time.RFC3339)
			case "queryLedgerState/utxo":
				if len(call.Params.Addresses) == 1 {
					if call.Params.Addresses[0] == wallet {
						time.Sleep(walletDelay)
					}
					result = addresses[call.Params.Addresses[0]]
				} else if len(call.Params.Refs) == 1 {
					result = refs[call.Params.Refs[0].Transaction.ID]
				}
			case "evaluateTransaction":
				// The vault output is the first input in ledger order.
				result = json.RawMessage(`[{"validator":{"purpose":"spend","index":0},"budget":{"memory":1000000,"cpu":100000000}}]`)
			default:
				return nil, fmt.Errorf("unexpected fixture RPC %q", call.Method)
			}
			wire, err := json.Marshal(map[string]any{"result": result})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(wire))}, err
		})
		client := &provider.Client{HTTP: &http.Client{Transport: transport}, OgmiosURL: "https://fixture.invalid/node", KoiosURL: "https://fixture.invalid"}
		tools := make(map[string]server.Handler)
		Register(tools, client, d)
		args := fmt.Sprintf(`{"changeAddress":%q,"vault_ref":%q,"advert_ref":%q,"payload":"test","valid_minutes":1,"ledger_decides":true}`,
			wallet, vaultTX+"#0", advertTX+"#0")
		text, err := tools["vector_build_vault_pay"](t.Context(), json.RawMessage(args))
		_, cbor, ok := strings.Cut(text, "**Unsigned TX CBOR:**\n```\n")
		if err != nil || !ok {
			t.Fatalf("Vault Pay after slow reads = %s, %v", text, err)
		}
		cbor, _, _ = strings.Cut(cbor, "\n")
		wire, err := hex.DecodeString(cbor)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conway.NewConwayTransactionFromCbor(wire)
		if err != nil {
			t.Fatal(err)
		}
		if tx.Body.ValidityIntervalStart() != uint64((end-start.UnixMilli())/1000) ||
			tx.Body.TTL() != uint64((wantUntil-start.UnixMilli())/1000) {
			t.Fatalf("Incorrect one-minute window: %d to %d", tx.Body.ValidityIntervalStart(), tx.Body.TTL())
		}
		outs := tx.Outputs()
		if len(outs) < 2 || outs[1].Datum() == nil {
			t.Fatal("Missing continuation datum")
		}
		next, err := datumOf(outs[1].Datum().Data)
		if err != nil || next.periodStart != wantUntil || next.spent.Cmp(outs[0].Amount()) != 0 {
			t.Fatalf("The payment must start a new period at the validity upper bound: %+v, %v", next, err)
		}
	})
}

func TestVaultEscrowRefundAndCoinFloor(t *testing.T) {
	const lo, hi = 1_800_000_000_000, 1_800_000_120_000
	owner := delegation.Delegator{Type: "PrincipalKey", Hash: strings.Repeat("ab", 28)}
	returned, err := (datum{kind: returnedKind, owner: owner}).encode()
	if err != nil {
		t.Fatal(err)
	}
	adv := marketplace.Advert{Status: "Active", Supplier: strings.Repeat("cd", 28), AgentID: strings.Repeat("ef", 32), Endpoint: "https://supplier.example", Capability: "demo.answer.v1", Price: 100_000, BuyerBond: 100_000, SupplierBond: 100_000, MaxProcessingMS: 25_000}
	ref, buyer := strings.Repeat("aa", 32)+"#0", strings.Repeat("bb", 28)
	plan, err := marketplace.PlanVaultEscrow(adv, ref, buyer, "test payload", lo, hi, fixtureVaultAddress, returned, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Lock <= 300_000 || plan.Lock != plan.Price+plan.BuyerBond+plan.SupplierBond || plan.Price != adv.Price || plan.SupplierBond != adv.SupplierBond || plan.DeliverBy != hi+205_000 {
		t.Fatalf("The floor must increase only the refundable buyer bond and preserve the processing time: %+v", plan)
	}
	escrow, err := p.Decode(plan.Datum)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := p.Fields(escrow, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	lockBuyer, err := p.Hex(fields[0], 28)
	if err != nil || lockBuyer != buyer {
		t.Fatalf("The delegate must be the escrow buyer: %s, %v", lockBuyer, err)
	}
	refund, err := p.Unwrap(fields[15])
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Fields(refund, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := p.Bech32(r[0])
	if err != nil || addr != fixtureVaultAddress {
		t.Fatalf("The escrow refund does not return to the vault: %s, %v", addr, err)
	}
	inline, err := p.Unwrap(r[1])
	if err != nil {
		t.Fatal(err)
	}
	v, err := datumOf(inline)
	if err != nil || v.kind != returnedKind || !sameOwner(v.owner, owner) {
		t.Fatalf("A refund must close as Returned for the original owner: %+v, %v", v, err)
	}
	// The CML fixture has the same datum and protocol minimum. This is the
	// continuation for a 4 AP3X payment in its first period.
	next := datum{kind: liveKind, owner: owner, delegation: strings.Repeat("aa", 32), spent: big.NewInt(4_000_000), periodStart: hi}
	raw, err := next.encode()
	if err != nil {
		t.Fatal(err)
	}
	pay, err := inlinePayment(fixtureVaultAddress, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := pay.EnsureMinUTXO(&ledger.Chain{Params: backend.ProtocolParameters{CoinsPerUtxoByte: "4310"}}); err != nil || pay.Lovelace != 1_271_450 {
		t.Fatalf("Incorrect continuing-output minimum: %d, %v", pay.Lovelace, err)
	}
}

func TestVaultNodeEvidence(t *testing.T) {
	const failed = `[{"validator":{"purpose":"spend","index":1},"error":{"code":3012,"message":"Script failed","data":{"validationError":"The machine terminated","traces":[]}}}]`
	const horizon = `[{"validator":{"purpose":"spend","index":1},"error":{"code":3004,"message":"Unable to create the evaluation context","data":{"reason":"PastHorizon"}}}]`
	for _, tc := range []struct {
		name, wire      string
		dropped, failed bool
		wantCode        int
		wantTraces      bool
	}{
		{"script refusal", failed, false, true, 3012, true},
		{"cannot evaluate", horizon, false, false, 3004, false},
		{"incomplete data is not evidence", failed, true, false, 0, false},
		{"a malformed validator proves nothing", `[{"validator":{"purpose":"spend"},"error":{"code":3012,"message":"Script failed"}}]`, false, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &provider.RPCError{Method: "evaluateTransaction", Code: 3010, RPCMessage: "Some scripts terminated.", Data: tc.wire, DataDropped: tc.dropped}
			verdict := judgeEvaluation(node)
			if verdict.refused != tc.failed || verdict.dataLost != tc.dropped {
				t.Fatalf("Incorrect verdict: %+v", verdict)
			}
			if tc.wantCode != 0 {
				if len(verdict.validators) != 1 || verdict.validators[0].code != tc.wantCode || (verdict.validators[0].traces != nil) != tc.wantTraces {
					t.Fatalf("Did not preserve the validator evidence: %+v", verdict.validators)
				}
			} else if len(verdict.validators) != 0 {
				t.Fatalf("Quoted incomplete evidence: %+v", verdict.validators)
			}
			if tc.dropped && !strings.Contains(notEvaluatedText(&verdict), "cannot tell whether a validator failed") {
				t.Fatal("The reply must not say that no validator failed when data was dropped")
			}
		})
	}
}

func TestVaultProofBindsSuccessfulPay(t *testing.T) {
	const ix = uint32(0)
	root, source := strings.Repeat("a1", 32), strings.Repeat("a2", 32)
	id := strings.Repeat("a3", 32)
	d := &deployment.Deployment{VaultHash: strings.Repeat("ab", 28), EscrowHash: strings.Repeat("ae", 28)}
	v := datum{kind: liveKind, owner: delegation.Delegator{Type: "PrincipalKey", Hash: strings.Repeat("cf", 28)}, delegation: id, periodStart: 1_800_000_000_000, spent: new(big.Int)}
	encoded, err := v.encode()
	if err != nil {
		t.Fatal(err)
	}
	value, err := p.Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	inline, err := data.EncodeJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	jsonOf := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	from := txIO{koiosRef: koiosRef{Hash: source, Index: new(uint32)}}
	from.Payment.Credential, from.Inline.Value = d.VaultHash, inline
	to := txIO{koiosRef: koiosRef{Hash: root, Index: new(uint32)}}
	to.Payment.Credential = d.EscrowHash
	tx := koiosTx{Hash: root, Inputs: jsonOf([]txIO{from}), Outputs: jsonOf([]txIO{to})}
	for _, tc := range []struct {
		name        string
		constructor uint
		valid       json.RawMessage
		paid        bool
		reason      string
		errText     string
	}{
		{"Pay", 0, json.RawMessage("true"), true, "", ""},
		{"Close", 1, json.RawMessage("true"), false, "not_a_payment", ""},
		{"failed Pay", 0, json.RawMessage("false"), false, "contract_failed", ""},
		{"incomplete Pay", 0, nil, false, "", "the answer is incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := scriptRun{Hash: d.VaultHash, Spends: &from.koiosRef, Valid: tc.valid}
			run.Input.Redeemer.Purpose = "spend"
			run.Input.Redeemer.Datum.Value = jsonOf(map[string]any{"constructor": tc.constructor, "fields": []any{}})
			wire := tx
			wire.Contracts = jsonOf([]scriptRun{run})
			proof, err := provePayment(wire, d, root, ix, id)
			if tc.errText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errText) {
					t.Fatalf("Expected an incomplete witness, got %+v, %v", proof, err)
				}
				return
			}
			if err != nil || proof.Paid != tc.paid || proof.Reason != tc.reason || tc.paid && proof.VaultRef != source+"#0" {
				t.Fatalf("Unexpected proof: %+v, %v", proof, err)
			}
		})
	}
}
