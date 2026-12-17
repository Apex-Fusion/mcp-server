package marketplace

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	minPayment   = 1_000_000
	minFee       = 500_000
	acceptWindow = 600_000
	signCopy     = "Sign it locally with vector_signer_sign { txCbor }, broadcast with vector_submit_transaction { signedTxCbor }, then confirm with vector_await_transaction { txHash }."
)

func validateAccept(e Escrow, buyer string, now int64) error {
	refuse := func(reason, rule string) error {
		return escrowSpendRefusal(reason, "Accept", rule)
	}
	if e.Buyer != buyer {
		return refuse("This escrow was posted by another key; you are not the buyer.", "the buyer key signs")
	}
	if e.State != "Submitted" || !e.HasSubmittedAt {
		return refuse("Escrow state is "+e.State+"; Accept needs Submitted.", "the state is Submitted")
	}
	if e.SubmittedAt > math.MaxInt64-acceptWindow || e.SupplierBond < 0 || e.BuyerBond < 0 || e.Price < 0 || e.Price > math.MaxInt64-e.SupplierBond {
		return errors.New("Invalid escrow amounts or submission time.")
	}
	if until := e.SubmittedAt + acceptWindow; now > until {
		closed := render.ISO(until)
		return refuse("Accept window closed at "+closed+"; the supplier may now Release.", "the validity range ends at most 600 s after the Submit")
	}
	return nil
}

func planAccept(e *Escrow, buyer string, to common.Address, now int64) (escrowSpendPlan, error) {
	if err := validateAccept(*e, buyer, now); err != nil {
		return escrowSpendPlan{}, err
	}
	until := e.SubmittedAt + acceptWindow
	from := now - 60_000
	if e.Identity {
		from = max(from, until-3_600_000)
	}
	pkh, err := hex.DecodeString(e.Supplier)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	supplier, err := common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, pkh, nil)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	refund, err := escrowBuyerPayout(e, to, e.BuyerBond, minPayment)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	plan := escrowSpendPlan{redeemer: spendAccept, from: from, until: until, secondsLeft: (until - now) / 1000,
		payouts: []*escrowPayout{plainEscrowPayout(supplier, e.Price+e.SupplierBond, minPayment), refund}}
	plan.signers.Add(e.Buyer, "buyer")
	return plan, nil
}

func raised(yes bool) string {
	if yes {
		return " (raised to the 1-unit minimum)"
	}
	return ""
}

func acceptText(e *Escrow, tx ledger.Build, change string, plan *escrowSpendPlan) (string, error) {
	amount, back := plan.payouts[0].lovelace(), plan.payouts[1].lovelace()
	to, seconds := plan.payouts[1].output.OutputAddress.String(), plan.secondsLeft
	var did *string
	layout, agent, bondTo, warn := "legacy", "", "", ""
	if e.Identity {
		s := "did:vector:" + e.AgentID
		did = &s
		layout = "identity"
		agent = "**Agent:** " + s + " (the escrow names it; its receipt must name it too)\n"
	}
	if to != change {
		bondTo = " to the escrow's refund address " + to
	}
	if seconds < 120 {
		warn = fmt.Sprintf("\n\n**Hurry:** only %d s remain in the accept window.", seconds)
	}
	md := fmt.Sprintf("# Unsigned Accept Built (Not Submitted)\n\n**Escrow:** `%s`\n%s"+
		"**Supplier receives:** %s%s at supplier key `%s`\n**Your bond back:** %s%s%s\n"+
		"**Estimated fee:** %s\n**Required signers:** `%s` (buyer; wallet (inputs, fee and collateral))%s\n\n"+
		"**Unsigned TX CBOR:**\n```\n%s\n```\n\n%s", e.Ref, agent, render.Units(amount), raised(amount > e.Price+e.SupplierBond), e.Supplier,
		render.Units(back), raised(back > e.BuyerBond), bondTo, render.Units(tx.Fee), e.Buyer, warn, tx.CBOR, signCopy)
	return render.WithJSON(md, struct {
		Ref      string         `json:"escrow_ref"`
		Layout   string         `json:"layout"`
		Agent    *string        `json:"agent_did"`
		Hash     string         `json:"tx_hash"`
		Signers  ledger.Signers `json:"required_signers"`
		Supplier string         `json:"supplier_pkh"`
		Paid     string         `json:"supplier_lovelace"`
		Back     string         `json:"buyer_lovelace"`
		Address  string         `json:"buyer_address"`
		Left     int64          `json:"seconds_left"`
	}{e.Ref, layout, did, tx.Hash, plan.signers, e.Supplier, strconv.FormatInt(amount, 10), strconv.FormatInt(back, 10), to, seconds})
}
