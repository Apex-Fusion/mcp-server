package policy

import (
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

const (
	ownInputsNote  = "counted from this signer's own inputs (resolved through Ogmios): their value less the change back to this signer, and at least the whole fee"
	allOutputsNote = "counted as every output not to this signer's address, plus the fee (fallback rule)"
	resolutionOff  = "input resolution is off (VECTOR_SIGNER_OGMIOS_URL is not set)"
)

type Limits struct{ PerTx, Daily *big.Int }

type Decision struct {
	Outflow            *big.Int
	Assets             int
	Rule, Note, Reason string
}

func Amount(n *big.Int) string {
	digits := n.String()
	sign := ""
	if n.Sign() < 0 {
		sign, digits = "-", digits[1:]
	}
	if len(digits) <= 6 {
		return sign + "0." + "000000"[:6-len(digits)] + digits
	}
	point := len(digits) - 6
	return sign + digits[:point] + "." + digits[point:]
}

func Evaluate(t *tx.Transaction, address, keyHash string, limits Limits, committed *big.Int, resolution Resolution) Decision {
	// Match the original address trim, including BOM but not NEL.
	address = strings.TrimFunc(address, func(r rune) bool { return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r)) })
	if !strings.HasPrefix(address, "addr") {
		address = ""
	}
	d := outflow(t, address, strings.ToLower(keyHash), resolution)
	switch {
	case address == "":
		d.Reason = "No own address available, so change cannot be distinguished from outflow. Refusing."
	case d.Outflow.Cmp(limits.PerTx) > 0:
		d.Reason = fmt.Sprintf("Net outflow %s AP3X exceeds the per-transaction limit of %s AP3X.",
			Amount(d.Outflow), Amount(limits.PerTx))
	default:
		var total big.Int
		if total.Add(committed, d.Outflow).Cmp(limits.Daily) > 0 {
			remaining := total.Sub(limits.Daily, committed)
			if remaining.Sign() < 0 {
				remaining.SetInt64(0)
			}
			d.Reason = fmt.Sprintf("Net outflow %s AP3X exceeds the remaining daily budget of %s AP3X (limit %s AP3X, already committed %s AP3X).",
				Amount(d.Outflow), Amount(remaining), Amount(limits.Daily), Amount(committed))
		}
	}
	return d
}

func outflow(t *tx.Transaction, address, keyHash string, resolution Resolution) Decision {
	var spent, collateral, term big.Int
	fundsInput, fallback := inputTotals(t, keyHash, resolution, &spent, &collateral)
	d := Decision{Outflow: new(big.Int), Rule: "own-inputs", Note: ownInputsNote}
	if fallback != "" {
		d.Rule, d.Note = "all-outputs", allOutputsNote+", because "+fallback
		d.Outflow.SetUint64(t.Fee)
	} else if fundsInput {
		d.Outflow.SetUint64(t.Fee)
	}

	for _, output := range t.Outputs {
		if address != "" && output.Address == address {
			if fallback == "" {
				spent.Sub(&spent, term.SetUint64(output.Lovelace))
			}
			continue
		}
		d.Assets += output.Assets
		if fallback != "" {
			d.Outflow.Add(d.Outflow, term.SetUint64(output.Lovelace))
		}
	}
	if fallback != "" {
		return d
	}

	for _, withdrawal := range t.Withdrawals {
		if withdrawal.KeyHash != "" && withdrawal.KeyHash == keyHash {
			spent.Add(&spent, term.SetUint64(withdrawal.Lovelace))
		}
	}
	if back := t.CollateralReturn; back != nil && address != "" && back.Address == address {
		collateral.Sub(&collateral, term.SetUint64(back.Lovelace))
	}
	// Is-valid is outside the signed body. Count the worse of normal spend and collateral loss.
	if spent.Cmp(d.Outflow) > 0 {
		d.Outflow.Set(&spent)
	}
	if collateral.Cmp(d.Outflow) > 0 {
		d.Outflow.Set(&collateral)
	}
	return d
}

func inputTotals(t *tx.Transaction, keyHash string, resolution Resolution, spent, collateral *big.Int) (fundsInput bool, fallback string) {
	if !resolution.resolved {
		if resolution.why == "" {
			return false, resolutionOff
		}
		return false, resolution.why
	}
	var term big.Int
	for _, group := range [...]struct {
		inputs []tx.Input
		total  *big.Int
	}{{t.Inputs, spent}, {t.Collateral, collateral}} {
		for _, input := range group.inputs {
			output, ok := resolution.outputs[input]
			if !ok {
				return false, "input " + refName(input) + " was not found unspent"
			}
			if output.paymentKeyHash != "" && output.paymentKeyHash == keyHash {
				group.total.Add(group.total, term.SetUint64(output.lovelace))
				fundsInput = true
			}
		}
	}
	if keyHash != "" && slices.Contains(t.RefundKeys, keyHash) {
		return false, "a certificate returns a deposit to this signer's key"
	}
	return fundsInput, ""
}

func refName(input tx.Input) string {
	return input.Hash + "#" + strconv.FormatUint(input.Index, 10)
}
