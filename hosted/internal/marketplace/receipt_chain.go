package marketplace

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/blinklabs-io/plutigo/data"
)

type jobSubmittedReceipt struct {
	hash, ref, via string
	spent          bool
}

const jobNotLocatable = "Submitted output not locatable: "

func jobReceiptHash(d escrowDatum) (string, bool) {
	value, _ := escrowOption(d.constr.Fields[escrowReceiptHash], "result_receipt_hash")
	if value == nil {
		return "", false
	}
	return hex.EncodeToString(value.(*data.ByteString).Inner), true
}

func (s jobService) locateSubmittedReceipt(ctx context.Context, post escrowOutput, given *escrowOutputRef) (*jobSubmittedReceipt, string) {
	if given != nil {
		found, err := s.readJobSubmitted(ctx, post, *given, "argument")
		if err != nil {
			return nil, jobNotLocatable + "the one you gave was refused: " + render.Cell(err.Error(), 400)
		}
		return found, ""
	}

	live, lineageErr := resolveEscrowOutput(ctx, s.c, s.d, post)
	if live != nil && lineageErr == nil {
		if live.datum.state != escrowSubmitted {
			return nil, fmt.Sprintf("the escrow is %s: the supplier has not put a receipt hash on chain", escrowStateNames[live.datum.state])
		}
		at := escrowOutputRef{hash: live.utxo.Id.Id().String(), index: live.utxo.Id.Index()}
		out, err := s.readEscrow(ctx, at)
		if err != nil {
			return nil, fmt.Sprintf("the Submitted output %s could not be read by its ref: %s", at, render.Cell(err.Error(), 400))
		}
		hash, found := jobReceiptHash(out.datum)
		// An Accept may have landed while the checks ran. Spent is fine,
		// but the recorded terms, value and datum must still agree.
		if !found || out.identity != post.identity || out.lovelace != post.lovelace ||
			out.identity && out.address != s.d.EscrowAddress || !out.datum.constr.Equal(live.datum.constr) {
			return nil, fmt.Sprintf("Koios describes the Submitted output %s differently when it is read by its ref; its receipt hash is not used", at)
		}
		return &jobSubmittedReceipt{hash: hash, ref: at.String(), spent: out.spent, via: "lineage"}, ""
	}

	lead := "the escrow has no live output"
	if lineageErr != nil {
		lead = fmt.Sprintf("the escrow's live output could not be resolved (%s)", render.Cell(lineageErr.Error(), 400))
	}
	rows, err := fetchEscrows(ctx, s.c, post.datum.fieldHex(escrowBuyer))
	if err != nil {
		why := err.Error()
		if !strings.HasPrefix(why, "list escrows: ") {
			why = "the request failed (network error or timeout)"
		}
		return nil, fmt.Sprintf("%s%s, and the indexer could not be asked (%s)", jobNotLocatable, lead, why)
	}
	refs := jobSubmittedRefs(rows, post)
	switch len(refs) {
	case 0:
		return nil, jobNotLocatable + lead + ", and the indexer lists no Submitted output of it"
	case 1:
		for ref := range refs {
			found, err := s.readJobSubmitted(ctx, post, ref, "indexer")
			if err != nil {
				return nil, fmt.Sprintf("%sthe indexer lists %s, which was refused: %s", jobNotLocatable, ref, render.Cell(err.Error(), 400))
			}
			return found, ""
		}
	}
	return nil, fmt.Sprintf("%sthe indexer lists %d Submitted outputs that match this escrow; pass submitted_ref to name the one", jobNotLocatable, len(refs))
}

// These rows are hints only. The exact layout, terms, value and spend chain
// of the one located output are checked against the chain after selection.
func jobSubmittedRefs(rows []json.RawMessage, post escrowOutput) map[escrowOutputRef]struct{} {
	d := post.datum
	expectedLayout := jobLayout(post.identity)
	buyer, supplier := d.fieldHex(escrowBuyer), d.fieldHex(escrowSupplier)
	advert := jobAdvertRef(d).String()
	capability := strings.TrimPrefix(supplierText(d.constr.Fields[escrowCapability].(*data.ByteString).Inner), "\ufeff")
	request, prompt := d.fieldHex(escrowRequestHash), d.fieldHex(escrowPromptHash)
	deliverBy, postedAt := float64(jobDatumInt(d, escrowDeliverBy)), float64(jobDatumInt(d, escrowPostedAt))
	var agent string
	if post.identity {
		agent = d.fieldHex(escrowAgentID)
	}
	matchText := func(row *jobObject, name, want string, fold bool) bool {
		got, ok := row.text(name)
		return ok && (got == want || fold && strings.EqualFold(got, want))
	}
	matchAmount := func(row *jobObject, name string, want int64) bool {
		text, ok := row.text(name)
		if !ok {
			return false
		}
		got, err := strconv.ParseUint(text, 10, 63)
		return err == nil && int64(got) == want
	}
	matchTime := func(row *jobObject, name string, want float64) bool {
		n, ok := row.values[name].(json.Number)
		if !ok {
			return false
		}
		got, _ := n.Float64()
		return got == want
	}
	refs := make(map[escrowOutputRef]struct{})
	for _, raw := range rows {
		row := supplierObject(supplierText(raw))
		if row == nil || row.values["state"] != "Submitted" {
			continue
		}
		if layout, ok := row.values["layout"]; ok && layout != expectedLayout {
			continue
		}
		if !matchText(row, "buyer_pkh", buyer, true) || !matchText(row, "supplier_pkh", supplier, true) ||
			!matchText(row, "advert_ref", advert, true) || !matchText(row, "capability_id", capability, false) ||
			!matchText(row, "request_spec_hash", request, true) || !matchText(row, "prompt_hash", prompt, true) ||
			!matchAmount(row, "payment_lovelace", d.price) || !matchAmount(row, "buyer_bond_lovelace", d.buyerBond) || !matchAmount(row, "supplier_bond_lovelace", d.supplierBond) ||
			!matchTime(row, "deliver_by", deliverBy) || !matchTime(row, "posted_at", postedAt) ||
			post.identity && !matchText(row, "agent_id", agent, true) {
			continue
		}
		ref, _ := row.text("utxo_ref")
		if at, err := jobRef(ref); err == nil {
			refs[at] = struct{}{}
		}
	}
	return refs
}

func (s jobService) readJobSubmitted(ctx context.Context, post escrowOutput, at escrowOutputRef, via string) (*jobSubmittedReceipt, error) {
	out, err := s.readEscrow(ctx, at)
	if err != nil {
		return nil, err
	}
	notOurs := func(why string, args ...any) error {
		return fmt.Errorf("UTxO %s does not belong to escrow %s: %s", at, post.ref, fmt.Sprintf(why, args...))
	}
	if out.identity != post.identity {
		return nil, notOurs("it is a %s escrow output and the escrow is a %s one.", jobLayout(out.identity), jobLayout(post.identity))
	}
	if out.identity && out.address != s.d.EscrowAddress {
		return nil, notOurs("it is not at the escrow address, where Claim and Submit write the escrow.")
	}
	if out.datum.state != escrowSubmitted {
		return nil, fmt.Errorf("UTxO %s is not a Submitted output: its datum is in state %s.", at, escrowStateNames[out.datum.state])
	}
	hash, ok := jobReceiptHash(out.datum)
	if !ok {
		return nil, fmt.Errorf("UTxO %s is a Submitted output without a receipt hash.", at)
	}
	if changed := out.datum.changedFields(post.datum); len(changed) != 0 {
		return nil, notOurs("its datum differs from that escrow's in %s, which Claim and Submit leave unchanged.", strings.Join(changed, ", "))
	}
	if out.lovelace != post.lovelace {
		return nil, notOurs("it holds %d lovelace where the Post output held %d.", out.lovelace, post.lovelace)
	}
	inputs := func(hashes []string) (map[string][]escrowOutputRef, error) {
		ctx, cancel := context.WithTimeout(ctx, jobKoiosBudget)
		defer cancel()
		rows, err := readEscrowInputs(ctx, s.c, hashes, post.credential)
		if err != nil {
			return nil, fmt.Errorf("Could not read escrow %s: %s", post.ref, marketKoiosFailure(err, "tx_info"))
		}
		return rows, nil
	}
	unknown := func() error {
		return fmt.Errorf("Cannot tell whether UTxO %s belongs to escrow %s: Koios does not know the transaction behind it yet; retry in a few seconds.", at, post.ref)
	}
	bySubmit, err := inputs([]string{at.hash})
	if err != nil {
		return nil, err
	}
	claimed, known := bySubmit[at.hash]
	if !known {
		return nil, unknown()
	}
	hashes := make([]string, 0, len(claimed))
	for _, from := range claimed {
		hashes = append(hashes, from.hash)
	}
	byClaim, err := inputs(hashes)
	if err != nil {
		return nil, err
	}
	for _, from := range claimed {
		refs, found := byClaim[from.hash]
		known = known && found
		if slices.Contains(refs, post.ref) {
			return &jobSubmittedReceipt{hash: hash, ref: at.String(), spent: out.spent, via: via}, nil
		}
	}
	if !known {
		return nil, unknown()
	}
	return nil, notOurs("it carries the escrow's fields, but it does not descend from that escrow by the spend chain.")
}
