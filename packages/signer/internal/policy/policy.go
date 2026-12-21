package policy

import (
	"fmt"
	"math/big"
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

type Limits struct {
	PerTx, Daily *big.Int
	// Opt-in applies to failed lookups, never to an unbounded loss.
	AllowFallback bool
}

type Decision struct {
	Outflow            *big.Int
	Assets             int
	Unbounded          bool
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
	d := outflow(t, address, strings.ToLower(keyHash), resolution, limits.AllowFallback)
	switch {
	case address == "":
		d.Reason = "No own address available, so change cannot be distinguished from outflow. Refusing."
	case d.Reason != "":
		return d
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

func outflow(t *tx.Transaction, address, keyHash string, resolution Resolution, allowFallback bool) Decision {
	var spent, collateral, term big.Int
	fundsInput, fallback := inputTotals(t, keyHash, resolution, &spent, &collateral)
	complete := fallback == ""
	if complete {
		for _, refund := range t.Refunds {
			if refund.KeyHash == "" || refund.KeyHash != keyHash {
				continue
			}
			if refund.Implicit {
				fallback = "a certificate returns a deposit to this signer's key"
				break
			}
			// Like a withdrawal, a returned deposit can fund an outgoing payment.
			spent.Add(&spent, term.SetUint64(refund.Lovelace))
		}
	}
	d := Decision{Outflow: new(big.Int), Rule: "own-inputs", Note: ownInputsNote}
	if fallback != "" {
		d.Rule, d.Note = "all-outputs", allOutputsNote+", because "+fallback
		if !complete && (resolution.resolved || resolution.why != "") && !allowFallback {
			d.Reason = "Input resolution is required: " + fallback + "."
		}
		d.Outflow.SetUint64(t.Fee)
		d.Outflow.Add(d.Outflow, term.SetUint64(t.Donation))
		d.Outflow.Add(d.Outflow, &t.Deposits)
		if t.Deposits.Sign() != 0 || t.Donation != 0 {
			d.Note += "; includes treasury donations and explicit deposits"
		}
		if t.UnknownDeposit {
			d.Unbounded = true
			d.Reason = "A certificate deposit has no explicit amount and the wallet debit cannot be determined."
		}
	} else if fundsInput {
		// Input debit already accounts for donations and deposits.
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
	if fallback == "" {
		for _, withdrawal := range t.Withdrawals {
			if withdrawal.KeyHash != "" && withdrawal.KeyHash == keyHash {
				spent.Add(&spent, term.SetUint64(withdrawal.Lovelace))
			}
		}
		if spent.Cmp(d.Outflow) > 0 {
			d.Outflow.Set(&spent)
		}
	}

	// is_valid is outside the signed body. Count the worse of the two
	// outcomes, never the sum of normal spend and collateral loss.
	back := t.CollateralReturn
	if complete {
		if back != nil && address != "" && back.Address == address {
			collateral.Sub(&collateral, term.SetUint64(back.Lovelace))
		}
	} else if len(t.Collateral) != 0 {
		if t.TotalCollateral == nil {
			d.Unbounded = true
			d.Reason = "Collateral exposure is unknown. Resolve all inputs or include total collateral."
			return d
		}
		// The ledger checks total = sum(collateral inputs) - collateral
		// return. With no owner information assume we fund every input.
		collateral.SetUint64(*t.TotalCollateral)
		if back != nil && back.Address != address {
			collateral.Add(&collateral, term.SetUint64(back.Lovelace))
		}
	}
	if len(t.Collateral) != 0 && fallback != "" {
		d.Note += "; also covers the larger loss if collateral is taken"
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
	return fundsInput, ""
}

func refName(input tx.Input) string {
	return input.Hash + "#" + strconv.FormatUint(input.Index, 10)
}
