package policy

import (
	"math/big"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

func TestEvaluateResolvedSpend(t *testing.T) {
	const own = "addr1change"
	key := strings.Repeat("a1", 28)
	spent := tx.Input{Hash: strings.Repeat("11", 32), Index: 1}
	script := tx.Input{Hash: strings.Repeat("22", 32), Index: 2}
	collateral := tx.Input{Hash: strings.Repeat("33", 32), Index: 3}
	limits := Limits{PerTx: big.NewInt(6), Daily: big.NewInt(7)}
	for _, test := range []struct {
		name                 string
		withdrawal, back     uint64
		foreignBack, missing bool
		refund               string
		want                 int64
		why                  string
	}{
		{name: "whole fee floor", back: 40, want: 2},
		{name: "success and failure are alternatives", withdrawal: 6, back: 35, want: 6},
		{name: "collateral return to a different address", withdrawal: 3, back: 39, foreignBack: true, want: 40},
		{name: "missing collateral", back: 40, missing: true, want: 62, why: "was not found unspent"},
		{name: "own deposit refund", back: 40, refund: key, want: 62, why: "a certificate returns a deposit to this signer's key"},
		{name: "someone else's deposit refund", back: 40, refund: strings.Repeat("b2", 28), want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			back := own
			if test.foreignBack {
				back = "addr1foreign"
			}
			transaction := tx.Transaction{
				Fee:        2,
				Inputs:     []tx.Input{spent, script},
				Collateral: []tx.Input{collateral},
				Outputs: []tx.Output{
					{Address: own, Lovelace: 20, Assets: 4},
					{Address: "addr1foreign", Lovelace: 60, Assets: 2},
				},
				CollateralReturn: &tx.Output{Address: back, Lovelace: test.back},
				Withdrawals: []tx.Withdrawal{
					{KeyHash: key, Lovelace: test.withdrawal},
					{Lovelace: 90}, // Script reward account.
				},
				Refunds: []tx.Refund{{KeyHash: test.refund, Implicit: true}},
			}
			outputs := map[tx.Input]resolvedOutput{spent: {key, 20}, script: {"", 80}}
			if !test.missing {
				outputs[collateral] = resolvedOutput{key, 40}
			}
			d := Evaluate(&transaction, " \ufeff"+own+"\u00a0", strings.ToUpper(key), limits, big.NewInt(1), Resolution{resolved: true, outputs: outputs})
			wantRule := "own-inputs"
			if test.why != "" {
				wantRule = "all-outputs"
			}
			if d.Outflow.Cmp(big.NewInt(test.want)) != 0 || d.Assets != 2 || d.Rule != wantRule ||
				!strings.Contains(d.Note, test.why) || (d.Reason == "") != (test.want <= 6) {
				t.Fatalf("unexpected decision: %+v", d)
			}
		})
	}
}

func TestEvaluateExactDailyBudget(t *testing.T) {
	const maxCoin = ^uint64(0)
	transaction := tx.Transaction{Fee: 1, Outputs: []tx.Output{
		{Address: "addr1foreign", Lovelace: maxCoin},
		{Address: "addr1other", Lovelace: maxCoin},
	}}
	outflow, _ := new(big.Int).SetString("36893488147419103231", 10)
	daily := new(big.Int).Add(outflow, big.NewInt(9))
	limits := Limits{PerTx: outflow, Daily: daily}
	committed := big.NewInt(9)
	accepted := Evaluate(&transaction, "addr1change", "", limits, committed, Resolution{})
	if accepted.Reason != "" || accepted.Outflow.Cmp(outflow) != 0 {
		t.Fatalf("budget at equality: %+v", accepted)
	}
	committed.Add(committed, big.NewInt(1))
	denied := Evaluate(&transaction, "addr1change", "", limits, committed, Resolution{})
	if !strings.Contains(denied.Reason, "Net outflow 36893488147419.103231 AP3X exceeds the remaining daily budget") {
		t.Fatalf("budget past the limit: %+v", denied)
	}
	if committed.Int64() != 10 || outflow.String() != "36893488147419103231" || daily.String() != "36893488147419103240" {
		t.Fatal("evaluation changed the caller's budget")
	}
}
