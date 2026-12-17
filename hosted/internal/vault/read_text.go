package vault

import (
	"fmt"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

func key(s string) string { return "`" + s + "`" }

func pageText(a getArgs, page vaultPage, now int64) (string, error) {
	const note = "A vault output reference changes with each payment: read by owner key hash or by delegation to find the current output."
	const anyone = "Anyone can write a vault output, so an output that names an owner is not a vault of that owner."
	const paging = "Each call reads the set again, so a set that changes between two calls can repeat a row or skip one at a page boundary."
	var by string
	switch {
	case a.VaultRef != "":
		by = "output " + key(render.Cell(a.VaultRef, 100))
	case a.Owner != "":
		by = "owner key hash " + key(a.Owner)
	default:
		by = "delegation " + key(a.Delegation)
	}
	items := make([]map[string]any, 0, len(page.items))
	var next any
	end := page.offset + len(page.items)
	if end < page.total {
		next = end
	}
	var md strings.Builder
	switch {
	case page.total == 0:
		fmt.Fprintf(&md, "# Vault Outputs\n\nNo vault output matches (%s). %s", by, note)
	case len(page.items) == 0:
		fmt.Fprintf(&md, "# Vault Outputs\n\nNo rows at offset %d: %d in total (%s).", page.offset, page.total, by)
	default:
		fmt.Fprintf(&md, "# Vault Outputs (%d to %d of %d)\n\nRead by %s, at %s. %s ", page.offset+1, end, page.total, by, render.ISO(now), note)
		if page.byDelegator {
			md.WriteString("The outputs whose owner is the delegator of their delegation come first, the one with the most AP3X first. ")
		} else {
			md.WriteString("The delegations could not be read for the order (5,000 or more exist, or the delegation cannot be read), so the order is by output reference only, Live outputs first. Each output of the page says whether its owner is the delegator of its delegation. ")
		}
		md.WriteString(anyone)
		if a.VaultRef == "" {
			md.WriteString(" The outputs of the page are confirmed on the node: a row that the node does not hold cannot pay.")
		}
		for _, r := range page.items {
			md.WriteString("\n\n")
			vaultSection(&md, r)
			items = append(items, vaultJSON(r))
		}
		if next != nil {
			fmt.Fprintf(&md, "\n\nMore outputs follow: call again with offset %d. %s", end, paging)
		}
	}
	return render.WithJSON(md.String(), map[string]any{
		"read_by": strings.ReplaceAll(by, "`", ""), "at": now, "total": page.total, "offset": page.offset, "limit": page.limit,
		"next_offset": next, "shown": len(items), "ordered_by_delegator": page.byDelegator, "outputs": items,
	})
}

func vaultJSON(row reading) map[string]any {
	o := row.output
	v := o.vault
	out := map[string]any{
		"vault_ref": o.ref, "kind": v.kind, "lovelace": coinString(o.lovelace), "address": o.address, "on_node": row.onNode,
		"owner": delegation.DelegatorJSON(v.owner), "delegation": nil, "spent": nil, "period_start": nil,
	}
	if v.kind == liveKind {
		out["delegation"], out["spent"], out["period_start"] = v.delegation, v.spent.String(), v.periodStart
	}
	live := row.live
	if live == nil {
		return out
	}
	out["delegation_live"] = live.delegationLive
	out["delegation_missing_parent"] = nil
	if live.missingParent != "" {
		out["delegation_missing_parent"] = live.missingParent
	}
	out["delegation_error"] = nil
	if live.err != nil {
		out["delegation_error"] = live.err.Error()
	}
	out["owner_is_delegator"], out["can_pay"], out["problems"] = live.ownerIsDelegator, live.allowance != nil, live.problems
	out["per_tx"], out["total"], out["period_ms"] = nil, nil, nil
	if l := live.limit; l != nil {
		out["per_tx"], out["total"], out["period_ms"] = coinString(l.PerTx), coinString(l.Total), l.PeriodMS
	}
	out["period_end"], out["period_running"], out["remaining"], out["next_max"] = nil, nil, nil, nil
	if a := live.allowance; a != nil {
		out["period_end"], out["period_running"], out["remaining"], out["next_max"] = a.end, a.running, a.remaining.String(), coinString(a.nextMax)
	}
	out["escrow_minimum"], out["build_floor"] = nil, nil
	if e := live.escrow; e != nil {
		out["escrow_minimum"], out["build_floor"] = coinString(e.minimum), coinString(e.buildFloor)
	}
	return out
}

func vaultSection(md *strings.Builder, r reading) {
	o, live := r.output, r.live
	v := o.vault
	fmt.Fprintf(md, "## %s vault output %s\n\n**Holds:** %s\n**Owner:** %s", v.kind, key(o.ref), ada(o.lovelace), render.Cell(delegation.DelegatorText(v.owner), 200))
	if !r.onNode {
		fmt.Fprintf(md, "\n**On the node:** no (%s)", notOnNode)
		if live != nil {
			md.WriteString("\n**Pays now:** no, because the node does not hold this output")
		}
		return
	}
	if live == nil {
		md.WriteString("\n\nAn escrow refund. Only its owner can spend it, with vector_build_vault_close; it never raises what the delegate can spend.")
		return
	}
	if live.err != nil {
		fmt.Fprintf(md, "\n**Delegation:** %s, which cannot be read: %s\n**Pays now:** unknown, because the delegation cannot be read", key(v.delegation), render.Cell(live.err.Error(), 300))
		return
	}
	fmt.Fprintf(md, "\n**Delegation:** %s, ", key(v.delegation))
	if live.delegationLive {
		md.WriteString("its token exists at the delegation address")
		if live.missingParent != "" {
			fmt.Fprintf(md, "; its parent %s does not exist (it was undelegated)", key(live.missingParent))
		}
	} else {
		md.WriteString("it does not exist: it was never made, or it was undelegated; the owner can still close this output")
	}
	a := live.allowance
	if a != nil {
		fmt.Fprintf(md, "\n**Pays now:** yes: a payment built now for %s on the escrow script passes the use checks (the shortest validity window, one minute before and after now), and the next payment may lock at least the ledger minimum of the smallest escrow output", delegation.HireAction)
	} else {
		reasons := "reasons"
		if len(live.problems) == 1 {
			reasons = "reason"
		}
		fmt.Fprintf(md, "\n**Pays now:** no, for %d %s (below)", len(live.problems), reasons)
	}
	if live.limit != nil {
		fmt.Fprintf(md, "\n**Limit:** %s\n**Period:** ", limitText(*live.limit))
		if v.periodStart == 0 {
			md.WriteString("no payment yet")
			if a != nil && a.running {
				md.WriteString(": the period of the limit counts from 0 and has not ended, so its total is a limit for the whole life of the vault")
			} else if a != nil {
				md.WriteString(": the first payment starts the period")
			}
		} else {
			md.WriteString("started " + render.ISO(v.periodStart))
			if a != nil && a.running {
				md.WriteString(", ends " + render.ISO(a.end))
			} else if a != nil {
				md.WriteString(", ended " + render.ISO(a.end))
			}
		}
		if v.spent.Sign() != 0 {
			md.WriteString("; spent " + fullUnits(v.spent) + " AP3X")
		}
		if v.periodStart != 0 && a != nil && !a.running {
			md.WriteString(" (a payment built now starts a new period; a payment opens its window a minute before the build, so the contract counts the old period for a minute after it ends)")
		}
	}
	if a != nil {
		period := "the next period"
		if a.running {
			period = "this period"
		}
		fmt.Fprintf(md, "\n**Still allowed:** %s AP3X in %s; the next payment may lock up to %s: the smallest of the limit per payment, what the period still allows, and the AP3X of the vault above the ledger minimum of its next output", fullUnits(a.remaining), period, ada(a.nextMax))
	}
	if e := live.escrow; e != nil {
		fmt.Fprintf(md, "\n**Smallest payment:** %s, the ledger minimum of the smallest escrow output (an Open escrow with the refund to this vault and the delegate key). vector_build_vault_pay locks at least %s, its own floor for the shortest datum, and a real advert needs more", ada(e.minimum), ada(e.buildFloor))
	}
	if a == nil {
		md.WriteString("\n\n**Why it cannot pay:**")
		for i, why := range live.problems {
			fmt.Fprintf(md, "\n%d. %s", i+1, render.Cell(why, 300))
		}
	}
}
