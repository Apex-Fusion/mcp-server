package vault

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

const mostListed = 5

type paymentAttempt struct {
	amount    int64
	spent     *big.Int
	limit     delegation.ValueLimit
	newPeriod bool
	gap       *delegation.Gap
	child     string
}

type validatorError struct {
	purpose     string
	index, code int
	message     string
	detail      *string
	traces      []string // nil means the provider did not supply a readable trace list.
}

type nodeVerdict struct {
	refused, dataLost    bool
	answer               string
	validators           []validatorError
	draft                []byte
	attempt              paymentAttempt
	vaultRef, scriptHash string
	cause                error
}

func (e *nodeVerdict) Error() string { return e.answer }
func (e *nodeVerdict) Unwrap() error { return e.cause }

func readValidators(raw string) []validatorError {
	var list []json.RawMessage
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	validators := make([]validatorError, 0, len(list))
	for _, item := range list {
		var row struct {
			Validator struct {
				Purpose *string
				Index   *int
			}
			Error struct {
				Code    *int
				Message *string
				Data    json.RawMessage
			}
		}
		if json.Unmarshal(item, &row) != nil || row.Validator.Purpose == nil || row.Validator.Index == nil || row.Error.Code == nil || row.Error.Message == nil {
			continue
		}
		v := validatorError{purpose: *row.Validator.Purpose, index: *row.Validator.Index, code: *row.Error.Code, message: *row.Error.Message}
		var details struct {
			ValidationError json.RawMessage
			Reason          json.RawMessage
			Traces          json.RawMessage
		}
		if json.Unmarshal(row.Error.Data, &details) == nil {
			detail := details.ValidationError
			if len(detail) == 0 || string(detail) == "null" {
				detail = details.Reason
			}
			if json.Unmarshal(detail, &v.detail) != nil {
				v.detail = nil
			}
			var traces []*string
			if json.Unmarshal(details.Traces, &traces) == nil && traces != nil {
				v.traces = make([]string, 0, len(traces))
				for _, trace := range traces {
					if trace == nil {
						v.traces = nil
						break
					}
					v.traces = append(v.traces, *trace)
				}
			}
		}
		validators = append(validators, v)
	}
	return validators
}

func payEvidence(err error, a paymentAttempt, vaultRef, scriptHash string) error {
	var evaluation *ledger.EvaluationError
	var rpc *provider.RPCError
	if !errors.As(err, &evaluation) || !errors.As(evaluation, &rpc) {
		return err // Neither a provider outage nor a local balance failure is a verdict.
	}
	verdict := judgeEvaluation(rpc)
	verdict.draft, verdict.attempt, verdict.vaultRef, verdict.scriptHash, verdict.cause = evaluation.Draft, a, vaultRef, scriptHash, err
	return &verdict
}

func judgeEvaluation(rpc *provider.RPCError) nodeVerdict {
	lost := rpc.DataDropped || rpc.DataTruncated
	var validators []validatorError
	if !lost {
		validators = readValidators(rpc.Data)
	}
	refused := rpc.Method == "evaluateTransaction" && rpc.Code == 3010 && slices.ContainsFunc(validators, func(v validatorError) bool { return v.code == 3012 })
	return nodeVerdict{refused: refused, dataLost: lost, answer: fmt.Sprintf("%d %s", rpc.Code, rpc.RPCMessage), validators: validators}
}

func inputOrder(draft []byte) []string {
	tx, err := conway.NewConwayTransactionFromCbor(draft)
	if err != nil {
		return nil
	}
	type input struct {
		hash  string
		index uint32
	}
	in := tx.Inputs()
	ordered := make([]input, len(in))
	for i, x := range in {
		ordered[i] = input{x.Id().String(), x.Index()}
	}
	slices.SortFunc(ordered, func(a, b input) int {
		if n := cmp.Compare(a.hash, b.hash); n != 0 {
			return n
		}
		return cmp.Compare(a.index, b.index)
	})
	refs := make([]string, len(ordered))
	for i, x := range ordered {
		refs[i] = formatRef(x.hash, x.index)
	}
	return refs
}

func validatorPlace(v validatorError, inputs []string, ref, scriptHash string) string {
	place := fmt.Sprintf("purpose %s, index %d", render.Cell(v.purpose, 24), v.index)
	if v.purpose != "spend" {
		return place + ": the draft of a vault payment runs one script, the vault script on a spend, so the builder cannot map this validator"
	}
	if inputs == nil {
		return place + ": the builder could not read the draft, so it cannot say which input that is"
	}
	if v.index < 0 || v.index >= len(inputs) {
		return fmt.Sprintf("%s: the draft has no input %d, so the builder cannot map this validator", place, v.index)
	}
	in := inputs[v.index]
	if in != ref {
		return fmt.Sprintf("%s: input %d of the draft is `%s`, which is not the vault output, so the builder cannot map this validator to the vault script", place, v.index, in)
	}
	return fmt.Sprintf("%s: input %d of the draft is the vault output `%s`, so this is the vault script `%s`, run with the redeemer Pay that the builder attached", place, v.index, ref, scriptHash)
}

func tracesText(traces []string) string {
	if traces == nil {
		return "Traces: the node gave no trace list that the builder can read, so the builder cannot tell whether the node names a rule."
	}
	if len(traces) == 0 {
		return "Traces: none. The deployed scripts carry no trace messages, so the node does not name the rule that failed."
	}
	var b strings.Builder
	b.WriteString("Traces: ")
	for i, t := range traces[:min(len(traces), mostListed)] {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "\"%s\"", render.Cell(t, 160))
	}
	if len(traces) > mostListed {
		fmt.Fprintf(&b, " and %d more", len(traces)-mostListed)
	}
	b.WriteByte('.')
	return b.String()
}

func answerText(v validatorError) string {
	s := fmt.Sprintf("Node answer: code %d, \"%s\"", v.code, render.Cell(v.message, 240))
	if v.detail != nil {
		s += "; detail: \"" + render.Cell(*v.detail, 300) + "\""
	}
	return s + "."
}

func refusedText(e *nodeVerdict) string {
	inputs := inputOrder(e.draft)
	var b strings.Builder
	b.WriteString("Failed to build vault payment: the LEDGER refused it. The node ran the scripts of the draft transaction, and a validator failed. Nothing was signed or submitted.\n\n")
	fmt.Fprintf(&b, "**The verdict of the node** (the answer of the ledger: %s):\n", render.Cell(e.answer, 200))
	for i, v := range e.validators[:min(len(e.validators), mostListed)] {
		fmt.Fprintf(&b, "%d. %s.\n   %s\n   %s\n", i+1, validatorPlace(v, inputs, e.vaultRef, e.scriptHash), answerText(v), tracesText(v.traces))
	}
	if len(e.validators) > mostListed {
		fmt.Fprintf(&b, "... and %d more validators.\n", len(e.validators)-mostListed)
	}
	a := e.attempt
	aboveTx, aboveTotal := a.amount > a.limit.PerTx, above(a.spent, a.limit.Total)
	tx, total, reset := "within", "within", ""
	if aboveTx {
		tx = "above"
	}
	if aboveTotal {
		total = "above"
	}
	if a.newPeriod {
		reset = ", and this payment starts a new period"
	}
	b.WriteString("\n**The builder's own reading** (not the verdict of the node: the builder worked it out from the chain and the advert, and the node does not confirm it):\n")
	fmt.Fprintf(&b, "- The payment takes %s from the vault: price + buyer bond + supplier bond.\n", render.AP3X(a.amount))
	fmt.Fprintf(&b, "- per_tx of the delegation is %s. The payment is %s it.\n", render.AP3X(a.limit.PerTx), tx)
	fmt.Fprintf(&b, "- The spending of the period after this payment would be %s. total is %s. The spending is %s it. The period is %d ms%s.\n", exactAP3X(a.spent), render.AP3X(a.limit.Total), total, a.limit.PeriodMS, reset)
	advice := "Lower the payment (an advert with a lower price or lower bonds), wait for the period to end, or ask the delegator for a wider delegation."
	if a.gap != nil {
		fmt.Fprintf(&b, "- The builder found no output for the parent delegation %s of %s: it was undelegated, or it is not confirmed yet. The draft has no reference input for it. The vault script needs every ancestor of the delegation, so it cannot pass with this chain: it fails at the gap, or at an earlier check of the links below it.\n", a.gap.ID, a.child)
		advice = "Ask the delegator for a new delegation. An undelegated parent ends every delegation below it."
	} else if !aboveTx && !aboveTotal {
		b.WriteString("- Both figures are within the limits. By this reading the refusal is for another rule of the vault script: the use checks of the delegation, the delegator, the other assets of the vault, or the value cap of an escrow.\n")
	}
	fmt.Fprintf(&b, "\n**Troubleshooting Tips:**\n1. The node judged the draft against the chain as it is now. %s\n", advice)
	b.WriteString("2. Build again without ledger_decides: the builder then checks the rules itself, names the rule that fails, or builds the transaction.")
	return b.String()
}

func notEvaluatedText(e *nodeVerdict) string {
	var b strings.Builder
	if e.dataLost {
		b.WriteString("Failed to build vault payment: the node answered the evaluation with an error, and the builder could not read the data of the error in full: the provider cut it or dropped it. The builder cannot tell whether a validator failed, so it gives no verdict on the payment: the ledger may have refused it. Nothing was signed or submitted.")
	} else {
		b.WriteString("Failed to build vault payment: the node did NOT evaluate the scripts of the payment. This is not a refusal by the ledger, and it is no verdict on the payment: no validator failed. Nothing was signed or submitted.")
	}
	fmt.Fprintf(&b, "\n\n**What the node said:** %s\n", render.Cell(e.answer, 240))
	for i, v := range e.validators[:min(len(e.validators), mostListed)] {
		fmt.Fprintf(&b, "%d. purpose %s, index %d: %s\n", i+1, render.Cell(v.purpose, 24), v.index, answerText(v))
	}
	b.WriteString("\n**Troubleshooting Tips:**\n")
	const withoutFlag = "Build again without ledger_decides: the builder then checks the rules itself, and runs the vault script on this machine."
	if e.dataLost {
		b.WriteString("1. " + withoutFlag)
	} else {
		b.WriteString("1. Build again, now or later, or with a shorter valid_minutes. The node could not make the evaluation: for example, its tip is old, or the validity range is beyond what it can foresee.\n2. " + withoutFlag)
	}
	return b.String()
}

func paySuccess(a payArgs, b ledger.Build, lo, hi int64, signers ledger.Signers, p marketplace.EscrowPlan, delegateKey, agentID string, next datum, kept int64, newPeriod bool, limit delegation.ValueLimit) (string, error) {
	var facts [][2]string
	if a.LedgerDecides {
		facts = append(facts, [2]string{"Ledger verdict", "the node ran the scripts of the draft transaction and none failed. The builder skipped its own checks, among them the indexer listing and the listing rule: an advert that no supplier can claim locks the vault funds until deliver_by"})
	}
	escrowRef, vaultRef := b.Hash+"#0", b.Hash+"#1"
	did := "did:vector:" + agentID
	reset := ""
	if newPeriod {
		reset = " (a new period starts)"
	}
	facts = append(facts,
		[2]string{"Escrow ref (after submit)", key(escrowRef)},
		[2]string{"Agent", did + " (the advert's agent)"},
		[2]string{"Escrow", fmt.Sprintf("%s = price %s + supplier bond %s + buyer bond %s; refunds go back to the vault for the owner", ada(p.Lock), render.Units(p.Price), render.Units(p.SupplierBond), render.Units(p.BuyerBond))},
		[2]string{"Deliver by", render.ISO(p.DeliverBy)},
		[2]string{"Vault keeps", fmt.Sprintf("%s at %s; spent %s of %s this period%s", ada(kept), vaultRef, fullUnits(next.spent), ada(limit.Total), reset)},
		[2]string{"Payload hash", key(p.PromptHash)},
	)
	details := map[string]any{
		"escrow_ref": escrowRef, "vault_ref": vaultRef, "did": did, "agent_id": agentID, "amount_lovelace": coinString(p.Lock),
		"vault_lovelace": coinString(kept), "spent": next.spent.String(), "period_start": next.periodStart, "new_period": newPeriod,
		"deliver_by": p.DeliverBy, "prompt_hash": p.PromptHash, "payload": a.Payload, "delegate_key": delegateKey,
	}
	if a.LedgerDecides {
		details["ledger_decides"] = true
	}
	return render.BuildText("Vault Payment Built", facts, b, lo, hi, signers, details, "")
}
