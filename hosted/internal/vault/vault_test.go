package vault

import (
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Salvionied/apollo/v2/backend"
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
