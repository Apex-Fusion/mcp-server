package policy

import (
	"math/big"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

func TestConservativeLossBound(t *testing.T) {
	const own = "addr1change"
	input, collateral := tx.Input{Hash: "i"}, tx.Input{Hash: "c"}
	complete := Resolution{resolved: true, outputs: map[tx.Input]resolvedOutput{
		input: {"key", 25}, collateral: {"key", 35},
	}}
	limits := Limits{PerTx: big.NewInt(10), Daily: big.NewInt(12)}
	declared := uint64(9)
	for _, test := range []struct {
		name                                  string
		resolved                              Resolution
		unknown, useCollateral, allowFallback bool
		total                                 *uint64
		back                                  string
		want                                  int64
		refusal                               string
	}{
		{name: "donation and explicit deposits at limit", want: 10},
		{name: "no double charge on resolved spend", resolved: complete, want: 10},
		{name: "known debit despite implicit deposit", resolved: complete, unknown: true, want: 10},
		{name: "unbounded deposit", unknown: true, want: 10, refusal: "certificate deposit"},
		{name: "no collateral total", useCollateral: true, want: 10, refusal: "Collateral exposure"},
		{name: "collateral lower than normal spend", useCollateral: true, total: &declared, back: own, want: 10},
		{name: "foreign collateral return", useCollateral: true, total: &declared, back: "addr1other", want: 35, refusal: "per-transaction"},
		{name: "resolved collateral without a total", resolved: complete, useCollateral: true, back: own, want: 10},
		{name: "missing input", resolved: Resolution{resolved: true}, want: 10, refusal: "resolution is required"},
		{name: "offline opt-in", resolved: Resolution{why: "lookup failed"}, allowFallback: true, want: 10},
		{name: "lookup failed without opt-in", resolved: Resolution{why: "lookup failed"}, want: 10, refusal: "resolution is required"},
		{name: "opt-in cannot authorize unbounded risk", resolved: Resolution{why: "lookup failed"}, useCollateral: true, allowFallback: true, want: 10, refusal: "Collateral exposure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			transaction := tx.Transaction{Inputs: []tx.Input{input}, Fee: 1, Donation: 3, UnknownDeposit: test.unknown,
				Outputs: []tx.Output{{Address: own, Lovelace: 15}, {Address: "addr1other", Lovelace: 2}}}
			transaction.Deposits.SetUint64(4)
			if test.useCollateral {
				transaction.Collateral = []tx.Input{collateral}
				transaction.TotalCollateral = test.total
				if test.back != "" {
					transaction.CollateralReturn = &tx.Output{Address: test.back, Lovelace: 26}
				}
			}
			limits.AllowFallback = test.allowFallback
			d := Evaluate(&transaction, own, "key", limits, big.NewInt(2), test.resolved)
			if d.Outflow.Cmp(big.NewInt(test.want)) != 0 || (d.Reason == "") != (test.refusal == "") || !strings.Contains(d.Reason, test.refusal) {
				t.Fatalf("wrong monetary decision: %+v", d)
			}
		})
	}
}

func TestExplicitRefundCanFundAnImplicitRegistration(t *testing.T) {
	in := tx.Input{Hash: "input"}
	resolved := Resolution{resolved: true, outputs: map[tx.Input]resolvedOutput{in: {"key", 12}}}
	tr := tx.Transaction{
		Inputs: []tx.Input{in}, Fee: 1, UnknownDeposit: true,
		Refunds: []tx.Refund{{KeyHash: "key", Lovelace: 3}, {KeyHash: "other", Lovelace: 100}},
		Outputs: []tx.Output{{Address: "addr1change", Lovelace: 10}},
	}
	for _, limit := range []int64{5, 4} {
		caps := Limits{PerTx: big.NewInt(limit), Daily: big.NewInt(10)}
		d := Evaluate(&tr, "addr1change", "key", caps, new(big.Int), resolved)
		if d.Unbounded || d.Outflow.String() != "5" || (d.Reason == "") != (limit == 5) {
			t.Fatalf("limit %d: wrong resolved refund decision: %+v", limit, d)
		}
	}
}
