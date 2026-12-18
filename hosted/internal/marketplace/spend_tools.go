package marketplace

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

type spendArgs struct {
	Change  string `json:"changeAddress"`
	Ref     string `json:"escrow_ref"`
	Minutes int    `json:"valid_minutes"`
}

// RegisterSpends registers the four marketplace escrow spends.
func RegisterSpends(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_build_marketplace_accept"] = escrowSpendHandler(c, d, spendAccept, "build accept",
		"The escrow must be in Submitted state; the refusal above names the state when one was found. If a receipt has arrived, verify it first with vector_marketplace_verify_receipt",
		"Accept must land within 600 s of Submit; after that the supplier may Release and keep everything locked (price + both bonds + any floor excess)",
		"The wallet needs one pure 5-unit output as collateral")
	tools["vector_build_marketplace_reclaim"] = escrowSpendHandler(c, d, spendReclaim, "build reclaim",
		"Reclaim opens only after deliver_by",
		"A Submitted escrow cannot be reclaimed: accept within 600 s of Submit; after that the supplier may Release and keep everything locked (price + both bonds + any floor excess)")
	tools["vector_build_marketplace_release"] = escrowSpendHandler(c, d, spendRelease, "build release",
		"Release opens 600 s after the Submit, when the buyer's accept window has passed; until then only the buyer can Accept",
		"The wallet's payment key must be the escrow's supplier key, and the wallet needs one pure 5-unit output as collateral")
	tools["vector_build_marketplace_refund_revoked"] = escrowSpendHandler(c, d, spendRefundRevoked, "build refund of a revoked agent",
		"RefundRevoked needs the agent record Revoked or Retired (Open or Claimed escrow), or Revoked with invalid_from at or before submitted_at (Submitted escrow)",
		"An escrow whose agent is still valid returns to the buyer by Reclaim after deliver_by (vector_build_marketplace_reclaim)",
		"The wallet needs about 1 AP3X for the fee and one pure output of at least 5 AP3X as collateral")
}

func escrowSpendHandler(c *provider.Client, d *deployment.Deployment, kind spendKind, action string, tips ...string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args spendArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		text, err := buildMarketplaceSpend(ctx, c, d, args, kind, 0)
		if err != nil {
			return render.Failure(action, err, tips...), nil
		}
		return text, nil
	}
}

func marketplaceSpendText(e *Escrow, plan *escrowSpendPlan, built ledger.Build, change string) (string, error) {
	if plan.redeemer == spendAccept {
		return acceptText(e, built, change, plan)
	}
	var did *string
	layout := "legacy"
	if e.Identity {
		s := "did:vector:" + e.AgentID
		did = &s
		layout = "identity"
	}
	pay := plan.payouts[0]
	amount := strconv.FormatInt(pay.lovelace(), 10)
	ref := "`" + e.Ref + "`"
	switch plan.redeemer {
	case spendReclaim:
		full := hasEscrowRefund(e)
		to := change
		var returned string
		if full {
			to = pay.output.OutputAddress.String()
			minimum := ""
			if pay.raised() {
				minimum = " (raised to the ledger minimum of the refund output)"
			}
			returned = fmt.Sprintf("**Returned:** %s%s: everything the escrow holds, to its refund address %s; anybody may submit this Reclaim", render.Units(pay.lovelace()), minimum, to)
		} else {
			returned = fmt.Sprintf("**Returned to you:** %s%s (price + supplier bond + buyer bond), and whatever else the escrow holds, as change", render.Units(pay.lovelace()), pay.plainRaiseNote())
		}
		agent := ""
		if did != nil {
			agent = "**Agent:** " + *did + " (the escrow names it; its receipt must name it too)\n"
		}
		signer := plan.signers[0]
		md := fmt.Sprintf("# Unsigned Reclaim Built (Not Submitted)\n\n**Escrow:** %s\n%s%s\n"+
			"**Estimated fee:** %s\n**Required signers:** `%s` (%s)\n\n**Unsigned TX CBOR:**\n```\n%s\n```\n\n%s",
			ref, agent, returned, render.Units(built.Fee), signer.KeyHash, strings.Join(signer.Roles, "; "), built.CBOR, signCopy)
		return render.WithJSON(md, map[string]any{
			"escrow_ref": e.Ref, "layout": layout, "agent_did": did, "tx_hash": built.Hash, "required_signers": plan.signers,
			"buyer_lovelace": amount, "buyer_address": to, "full_refund": full,
		})
	case spendRelease:
		facts := [][2]string{{"Escrow", ref + " (" + layout + " layout)"}}
		if did != nil {
			facts = append(facts, [2]string{"Agent", *did})
		}
		facts = append(facts, [2]string{"Supplier receives", fmt.Sprintf("%s AP3X%s (payment + both bonds) at %s, and whatever else the escrow holds as change",
			render.Units(pay.lovelace()), pay.plainRaiseNote(), change)})
		return render.BuildText("Escrow Release Built", facts, built, plan.from, plan.until, plan.signers, map[string]any{
			"escrow_ref": e.Ref, "layout": layout, "agent_did": did, "supplier_lovelace": amount,
		}, "")
	case spendRefundRevoked:
		to := pay.output.OutputAddress.String()
		facts := [][2]string{
			{"Escrow", ref}, {"Agent", *did + " (record " + plan.status + ", read as a reference input)"},
			{"Refund", fmt.Sprintf("%s AP3X: everything the escrow holds, to %s", render.Units(pay.lovelace()), to)},
		}
		return render.BuildText("RefundRevoked Built", facts, built, plan.from, plan.until, plan.signers, map[string]any{
			"escrow_ref": e.Ref, "agent_did": did, "record_status": plan.status, "buyer_lovelace": amount, "buyer_address": to,
		}, "")
	default:
		return "", fmt.Errorf("unknown escrow spend redeemer %d", plan.redeemer)
	}
}
