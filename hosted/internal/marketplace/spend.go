package marketplace

import (
	"context"
	"errors"
	"fmt"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

type spendKind byte

const (
	spendAccept spendKind = 2 + iota
	spendReclaim
	spendRelease
	spendRefundRevoked
)

type escrowSpendPlan struct {
	redeemer    spendKind
	from, until int64
	payouts     []*escrowPayout
	refs        []common.Utxo
	signers     ledger.Signers
	status      string
	secondsLeft int64
}

func buildMarketplaceSpend(ctx context.Context, c *provider.Client, d *deployment.Deployment, args spendArgs, kind spendKind, now int64) (string, error) {
	if kind == spendRefundRevoked && d == nil {
		return "", errors.New(deployment.NotConfigured)
	}
	chain, err := ledger.Open(ctx, c, args.Change)
	if err != nil {
		return "", err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	e, err := Resolve(ctx, c, d, args.Ref)
	if err != nil {
		return "", err
	}
	now, err = chain.EscrowTime(now)
	if err != nil {
		return "", fmt.Errorf("Could not read the chain clock from the node: %s", escrowNodeFailure(err))
	}
	keyHash := wallet.String()
	var plan escrowSpendPlan
	switch kind {
	case spendAccept:
		plan, err = planAccept(&e, keyHash, chain.Address, now)
	case spendReclaim:
		plan, err = planReclaim(&e, keyHash, chain.Address, now)
	case spendRelease:
		plan, err = planRelease(&e, keyHash, chain.Address, now, args.Minutes)
	case spendRefundRevoked:
		plan, err = planRefundRevoked(ctx, c, d, &e, now, args.Minutes)
	}
	if err != nil {
		return "", fmt.Errorf("%w (escrow %s)", err, e.Ref)
	}
	built, err := finishEscrowSpend(ctx, chain, d, &e, &plan)
	if err != nil {
		return "", err
	}
	plan.signers.Add(keyHash, ledger.WalletRole)
	return marketplaceSpendText(&e, &plan, built, args.Change)
}

func escrowSpendRefusal(message, redeemer, rule string) error {
	return fmt.Errorf("%s The escrow contract refuses the same transaction on chain (%s: %s).", message, redeemer, rule)
}

// Slots start on whole seconds. Start at the first slot strictly after the
// deadline so the ledger cannot round the lower bound down past it.
func nextEscrowSecond(deadline int64) int64 {
	return (deadline/1000 + 1) * 1000
}

func hasEscrowRefund(e *Escrow) bool {
	return e.Identity && (e.RefundAddress != "" || e.refundPointer)
}

func planReclaim(e *Escrow, wallet string, to common.Address, now int64) (escrowSpendPlan, error) {
	full := hasEscrowRefund(e)
	if !full && e.Buyer != wallet {
		return escrowSpendPlan{}, escrowSpendRefusal("This escrow was posted by another key; you are not the buyer.", "Reclaim", "without a refund address, the buyer key signs")
	}
	if e.State != "Open" && e.State != "Claimed" {
		return escrowSpendPlan{}, escrowSpendRefusal("Escrow state is "+e.State+"; Reclaim needs Open or Claimed.", "Reclaim", "the state is Open or Claimed")
	}
	opens := nextEscrowSecond(e.DeliverBy)
	if now < opens {
		message := fmt.Sprintf("Reclaim opens at %s: deliver_by is %s, and the validity range may start only on a whole second after it.", render.ISO(opens), render.ISO(e.DeliverBy))
		return escrowSpendPlan{}, escrowSpendRefusal(message, "Reclaim", "the validity range starts at or after deliver_by")
	}
	plan := escrowSpendPlan{redeemer: spendReclaim, from: max(opens, now-60_000), until: now + 600_000}
	if full {
		payout, err := fullEscrowRefund(e, to)
		if err != nil {
			return escrowSpendPlan{}, err
		}
		plan.payouts = []*escrowPayout{payout}
	} else {
		plan.payouts = []*escrowPayout{plainEscrowPayout(to, e.Price+e.BuyerBond+e.SupplierBond, minPayment)}
		plan.signers.Add(e.Buyer, "buyer")
	}
	return plan, nil
}

func planRelease(e *Escrow, wallet string, to common.Address, now int64, minutes int) (escrowSpendPlan, error) {
	from, until, err := ledger.WindowAt(now, minutes)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	if e.Supplier != wallet {
		return escrowSpendPlan{}, escrowSpendRefusal("This escrow was posted for another supplier key; you are not its supplier.", "Release", "the supplier key signs")
	}
	if e.State != "Submitted" || !e.HasSubmittedAt {
		return escrowSpendPlan{}, escrowSpendRefusal("Escrow state is "+e.State+"; Release needs Submitted.", "Release", "the state is Submitted")
	}
	windowEnds := e.SubmittedAt + acceptWindow
	opens := nextEscrowSecond(windowEnds)
	if now < opens {
		message := fmt.Sprintf("Release opens at %s: the buyer may accept until %s, 600 s after the Submit, and the validity range may start only on a whole second after that.", render.ISO(opens), render.ISO(windowEnds))
		return escrowSpendPlan{}, escrowSpendRefusal(message, "Release", "the validity range starts at or after the end of the accept window")
	}
	plan := escrowSpendPlan{
		redeemer: spendRelease, from: max(opens, from), until: until,
		payouts: []*escrowPayout{plainEscrowPayout(to, e.Price+e.SupplierBond+e.BuyerBond, minPayment)},
	}
	plan.signers.Add(e.Supplier, "supplier")
	return plan, nil
}

func refundRevokedReason(e *Escrow, status identity.Status) string {
	switch e.State {
	case "Open", "Claimed":
		if status.Type != "Revoked" && status.Type != "Retired" {
			return fmt.Sprintf("the escrow is %s and the agent's record is %s; RefundRevoked needs the record Revoked or Retired", e.State, status.Type)
		}
	case "Submitted":
		if status.Type != "Revoked" || status.InvalidFrom == nil {
			name := status.Type
			if name == "Revoked" {
				name = "Revoked without invalid_from"
			}
			return fmt.Sprintf("the escrow is Submitted and the agent's record is %s; RefundRevoked needs the record Revoked with invalid_from at or before submitted_at", name)
		}
		if !e.HasSubmittedAt || *status.InvalidFrom > e.SubmittedAt {
			when := "an unknown time"
			if e.HasSubmittedAt {
				when = render.ISO(e.SubmittedAt)
			}
			return fmt.Sprintf("the escrow was submitted at %s, before the revocation took effect (%s): the work was done while the agent was valid", when, render.ISO(*status.InvalidFrom))
		}
	default:
		return fmt.Sprintf("the escrow is %s; RefundRevoked needs Open, Claimed or Submitted", e.State)
	}
	return ""
}

func planRefundRevoked(ctx context.Context, c *provider.Client, d *deployment.Deployment, e *Escrow, now int64, minutes int) (escrowSpendPlan, error) {
	if !e.Identity {
		return escrowSpendPlan{}, errors.New("RefundRevoked exists only for identity-marketplace escrows (Part 2 Section 6.1); a legacy escrow returns its funds by Reclaim after deliver_by. The legacy escrow contract has no such redeemer, so the chain refuses it.")
	}
	record, err := identity.Find(ctx, c, d, e.AgentID)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	if record == nil {
		return escrowSpendPlan{}, escrowSpendRefusal("The agent did:vector:"+e.AgentID+" of the escrow has no record in the identity registry, so RefundRevoked cannot show its status.", "RefundRevoked", "the record of the agent is a reference input")
	}
	status := record.Record.Status
	if reason := refundRevokedReason(e, status); reason != "" {
		return escrowSpendPlan{}, escrowSpendRefusal("RefundRevoked is not allowed: "+reason+".", "RefundRevoked", "refund_allowed")
	}
	from, until, err := ledger.WindowAt(now, minutes)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	var to common.Address
	if !hasEscrowRefund(e) {
		var key common.Blake2b224
		if err := key.UnmarshalText([]byte(e.Buyer)); err != nil {
			return escrowSpendPlan{}, err
		}
		to, err = common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, key[:], nil)
		if err != nil {
			return escrowSpendPlan{}, err
		}
	}
	payout, err := fullEscrowRefund(e, to)
	if err != nil {
		return escrowSpendPlan{}, err
	}
	return escrowSpendPlan{
		redeemer: spendRefundRevoked, from: from, until: until,
		payouts: []*escrowPayout{payout}, refs: []common.Utxo{record.UTxO}, status: status.Type,
	}, nil
}

func finishEscrowSpend(ctx context.Context, chain *ledger.Chain, d *deployment.Deployment, e *Escrow, plan *escrowSpendPlan) (ledger.Build, error) {
	if e.Identity && plan.until-plan.from > 3_600_000 {
		err := escrowSpendRefusal("The validity range would be longer than one hour (Part 2 Section 6.1); nothing was built.", "every redeemer", "the validity range is at most one hour")
		return ledger.Build{}, fmt.Errorf("%w (escrow %s)", err, e.Ref)
	}
	for _, payout := range plan.payouts {
		if err := payout.EnsureMinUTXO(chain); err != nil {
			return ledger.Build{}, fmt.Errorf("%w (escrow %s)", err, e.Ref)
		}
	}
	if err := chain.CheckCollateral(); err != nil {
		return ledger.Build{}, errors.New("Collateral required: the wallet must hold one pure output of at least 5 units. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	ref, err := Reference(ctx, chain.Node, d, e.Identity)
	if err != nil {
		return ledger.Build{}, err
	}
	chain.Refs = make([]common.Utxo, 1, 1+len(plan.refs))
	chain.Refs[0] = ref
	chain.Refs = append(chain.Refs, plan.refs...)
	chain.UseNodeEvaluation = !e.Identity
	tx, err := chain.NewTx()
	if err != nil {
		return ledger.Build{}, err
	}
	if err := chain.EscrowWindow(tx, plan.from, plan.until); err != nil {
		return ledger.Build{}, err
	}
	var redeemer common.Datum
	if err := redeemer.UnmarshalCBOR([]byte{0xd8, 121 + byte(plan.redeemer), 0x80}); err != nil {
		return ledger.Build{}, err
	}
	tx.Spend(e.Live, redeemer)
	for _, payout := range plan.payouts {
		tx.AddPayment(payout)
	}
	for _, signer := range plan.signers {
		var key common.Blake2b224
		if err := key.UnmarshalText([]byte(signer.KeyHash)); err != nil {
			return ledger.Build{}, err
		}
		tx.AddRequiredSigner(key)
	}
	return ledger.Finish(tx, minFee)
}
