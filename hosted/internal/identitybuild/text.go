package identitybuild

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

func endpointFacts(record identity.Record) ([][2]string, *string) {
	if record.Endpoint != "" {
		endpoint := textOf(record.Endpoint, "0x"+record.Endpoint)
		return [][2]string{{"Endpoint", render.Cell(endpoint, 256)}}, &endpoint
	}
	facts := [][2]string{{"Endpoint", "none"}}
	if record.Lineage.Type != "Subagent" {
		facts = append(facts, [2]string{"Warning", "no endpoint, so the catalogs, the agent card and protocol detection stay empty for this agent. Add one with the endpoint input of vector_build_identity_update"})
	}
	return facts, nil
}

func (b *builder) text(title string, facts [][2]string, result builtResult, details map[string]any, note string) (string, error) {
	return render.BuildText(title, facts, result.tx, b.window.lo, b.window.hi, result.signers, details, note)
}

func (b *builder) createText(title string, r createResult, facts [][2]string, details map[string]any, endpoint *string) (string, error) {
	facts = append(facts, [2]string{"Created at", render.ISO(r.record.CreatedAt)})
	details["did"] = did(r.id)
	details["id"] = r.id
	details["record_output_index"] = r.index
	details["deposit_lovelace"] = strconv.FormatInt(r.deposit, 10)
	details["created_at"] = r.record.CreatedAt
	details["endpoint"] = endpoint
	return b.text(title, facts, r.builtResult, details, "")
}

func (b *builder) registrationText(in registerInput, r createResult) (string, error) {
	name := ""
	if in.Name != nil {
		name = *in.Name
	}
	facts := [][2]string{
		{"DID", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again for a new DID)", did(r.id), r.seed)},
		{"Name", render.Cell(name, 64)},
	}
	endpoints, endpoint := endpointFacts(r.record)
	facts = append(facts, endpoints...)
	kind := "independent agent"
	if lineage := r.record.Lineage; lineage.Type == "Subagent" {
		kind = fmt.Sprintf("subagent of %s at depth %d", did(lineage.Parent), lineage.Depth)
	}
	facts = append(facts, [2]string{"Kind", kind}, [2]string{"Record output", b.createOutput(r)})
	return b.createText("Identity Registration Built", r, facts, map[string]any{"seed": r.seed}, endpoint)
}

func (b *builder) adoptionText(r adoptResult) (string, error) {
	legacy := legacyDID(r.id)
	input := ledger.Ref(r.legacy.utxo)
	owner := r.legacy.record.Owner.Hash
	facts := [][2]string{
		{"DID", fmt.Sprintf("%s (adopted from %s; the identifier stays)", did(r.id), legacy)},
		{"Legacy record", fmt.Sprintf("%s, owner key hash %s, %s AP3X: the legacy Deregister spends it and the legacy Burn burns its token", input, owner, render.Units(r.legacy.utxo.Output.Amount().Int64()))},
		{"Name", render.Cell(textOf(r.record.Name, r.record.Name), 64)},
	}
	endpoints, endpoint := endpointFacts(r.record)
	facts = append(facts, endpoints...)
	var copied, given []string
	for _, field := range profileOrder {
		if r.profileFrom[field] == "legacy" {
			copied = append(copied, field)
		} else {
			given = append(given, field)
		}
	}
	proof := "computed from the published allowlist"
	if r.proofFrom == "given" {
		proof = "as given"
	}
	facts = append(facts,
		[2]string{"Profile", fmt.Sprintf("copied from the legacy record: %s; given: %s", orText(strings.Join(copied, ", "), "none"), orText(strings.Join(given, ", "), "none"))},
		[2]string{"Allowlist proof", fmt.Sprintf("%d nodes, %s; it leads to the deployment's root", len(r.proof), proof)},
		[2]string{"Record output", b.createOutput(r.createResult)},
		[2]string{"Owner output", fmt.Sprintf("#%d: 10 AP3X to %s (the legacy Deregister needs one output of at least 10 AP3X to the owner key)", r.ownerIndex, r.ownerAddress)},
	)
	return b.createText("Identity Adoption Built", r.createResult, facts, map[string]any{
		"legacy_did": legacy, "legacy_utxo": input, "legacy_owner": owner,
		"proof": r.proof, "proof_from": r.proofFrom, "profile_from": r.profileFrom,
		"owner_output_index": r.ownerIndex, "owner_address": r.ownerAddress,
	}, endpoint)
}

func (b *builder) createOutput(r createResult) string {
	return fmt.Sprintf("#%d at %s, deposit %s AP3X", r.index, b.deployment.IdentityAddress, render.Units(r.deposit))
}

var spendTitles = [...]string{
	updateAction: "Identity Update Built", changeControllerAction: "Controller Change Built",
	suspendAction: "Suspension Built", unsuspendAction: "Unsuspension Built", revokeAction: "Revocation Built",
	retireAction: "Retirement Built", reclaimAction: "Reclaim Built", setSuccessorAction: "Successor Built",
	bumpEpochAction: "End Subagents Built", recoverInitAction: "Recovery Start Built",
	recoverCancelAction: "Recovery Cancel Built", recoverFinalizeAction: "Recovery Completion Built",
}

func (b *builder) spendText(r spendResult) (string, error) {
	facts := [][2]string{
		{"DID", did(r.id)},
		{"Action", r.action.String() + ": " + render.Cell(r.summary, 400)},
		{"Record output", fmt.Sprintf("#%d at %s, %s AP3X", r.index, b.deployment.IdentityAddress, render.Units(r.lovelace))},
	}
	details := map[string]any{"did": did(r.id), "id": r.id, "action": r.action.String(), "record_output_index": r.index, "record_lovelace": strconv.FormatInt(r.lovelace, 10)}
	note := ""
	status := r.next.Status
	switch r.action {
	case updateAction:
		endpoints, endpoint := endpointFacts(r.next)
		facts = append(facts, endpoints...)
		for _, change := range r.changes {
			facts = append(facts, [2]string{"Change", render.Cell(change, 400)})
		}
		for _, note := range r.notes {
			facts = append(facts, [2]string{"Note", render.Cell(note, 400)})
		}
		details["changes"], details["notes"], details["endpoint"] = r.changes, r.notes, endpoint
	case changeControllerAction, recoverFinalizeAction:
		key := r.next.Controller
		hash := identity.KeyHash(key)
		facts = append(facts, [2]string{"New controller", "key hash " + hash},
			[2]string{"Subagent epoch", fmt.Sprintf("%d (every subagent created under an older epoch ends)", r.next.SubagentEpoch)})
		details["new_controller"], details["new_controller_key_hash"], details["subagent_epoch"] = key, hash, r.next.SubagentEpoch
	case suspendAction, unsuspendAction:
		if r.action == suspendAction {
			fresh := status.Holds[len(status.Holds)-1]
			facts = append(facts, [2]string{"New hold", render.Cell(holdText(fresh), 300)})
			details["hold"] = holdJSON(fresh)
		} else {
			details["author"], details["status"] = signerRef(r.author), status.Type
		}
		facts = append(facts, holdFacts(r)...)
		entries := make([]map[string]any, len(status.Holds))
		for i, hold := range status.Holds {
			entries[i] = holdJSON(hold)
		}
		dropped := make([]map[string]any, len(r.dropped))
		for i, d := range r.dropped {
			dropped[i] = holdJSON(d.hold)
			dropped[i]["why"] = d.why
		}
		details["holds"], details["dropped"] = entries, dropped
	case revokeAction:
		successor, label := successorText(status.Successor)
		facts = append(facts, [2]string{"Revoked by", identity.SignerText(status.By)}, [2]string{"Reason", reasonText(status.Reason)},
			[2]string{"At", render.ISO(status.At)}, [2]string{"Invalid from", optionalTime(status.InvalidFrom, "not set")}, [2]string{"Successor", label})
		details["status"], details["by"], details["reason"], details["reason_name"] = status.Type, signerRef(status.By), status.Reason, reasonName(status.Reason)
		details["at"], details["invalid_from"], details["successor"] = status.At, status.InvalidFrom, successor
		note = "A revocation is final: the record cannot become live again."
	case retireAction:
		successor, label := successorText(status.Successor)
		facts = append(facts, [2]string{"Retired at", render.ISO(status.At)}, [2]string{"Successor", label},
			[2]string{"Returned to the wallet", render.Units(r.returned) + " AP3X"})
		details["status"], details["at"], details["successor"], details["returned_lovelace"] = status.Type, status.At, successor, strconv.FormatInt(r.returned, 10)
		note = "A retirement is final: the record cannot become live again."
	case reclaimAction:
		facts = append(facts, [2]string{"Returned to the wallet", fmt.Sprintf("%s AP3X (the tombstone keeps the ledger minimum of %s AP3X)", render.Units(r.returned), render.Units(r.lovelace))})
		details["returned_lovelace"] = strconv.FormatInt(r.returned, 10)
	case setSuccessorAction:
		successor := did(status.Successor)
		facts = append(facts, [2]string{"Successor", successor}, [2]string{"Status", status.Type})
		details["successor"], details["status"] = successor, status.Type
	case recoverInitAction, recoverCancelAction:
		if pending := r.next.PendingRecovery; r.action == recoverInitAction {
			hash := identity.KeyHash(pending.NewController)
			facts = append(facts, [2]string{"New controller", "key hash " + hash})
			details["new_controller"], details["new_controller_key_hash"], details["effective_after"] = pending.NewController, hash, pending.EffectiveAfter
		}
		indices := make([]string, len(r.guardians))
		for i, index := range r.guardians {
			indices[i] = strconv.Itoa(index)
		}
		facts = append(facts, [2]string{"Guardians", "party indices " + strings.Join(indices, ", ")})
		details["guardians"] = r.guardians
		if r.action == recoverInitAction {
			facts = append(facts, [2]string{"Can complete from", render.ISO(r.next.PendingRecovery.EffectiveAfter)})
		}
	}
	return b.text(spendTitles[r.action], facts, builtResult{r.tx, r.signers}, details, note)
}

func successorText(id string) (any, string) {
	if id == "" {
		return nil, "none"
	}
	value := did(id)
	return value, value
}

func holdText(hold identity.Hold) string {
	return fmt.Sprintf("%s, %s, %s to %s", identity.SignerText(hold.By), reasonText(hold.Reason), render.ISO(hold.Since), render.ISO(hold.Until))
}

func reasonName(code int64) any {
	if s, ok := reasons[code]; ok {
		return s
	}
	return nil
}

func holdJSON(hold identity.Hold) map[string]any {
	return map[string]any{"by": signerRef(hold.By), "reason": hold.Reason, "reason_name": reasonName(hold.Reason), "since": hold.Since, "until": hold.Until}
}

func holdFacts(r spendResult) [][2]string {
	kept := make([]string, len(r.kept))
	for i, hold := range r.kept {
		kept[i] = holdText(hold)
	}
	dropped := make([]string, len(r.dropped))
	for i, hold := range r.dropped {
		dropped[i] = holdText(hold.hold) + " (" + hold.why + ")"
	}
	status := r.next.Status.Type
	if status == "Suspended" {
		status = fmt.Sprintf("Suspended (%d in the hold list)", len(r.next.Status.Holds))
	}
	return [][2]string{
		{"Holds kept", orText(render.Cell(strings.Join(kept, "; "), 600), "none")},
		{"Holds dropped", orText(render.Cell(strings.Join(dropped, "; "), 600), "none")},
		{"New status", status},
	}
}
