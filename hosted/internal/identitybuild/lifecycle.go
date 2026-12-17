package identitybuild

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	dp "github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const module1VerdictsOnly = "Module-1 acts only through its dispute verdicts, which anybody applies with the verdict token (Part 2 Section 3.8); no tool acts in its name"

var (
	reasons = map[int64]string{
		0: "unspecified", 1: "keyCompromise", 3: "affiliationChanged", 4: "superseded", 5: "cessationOfOperation",
		6: "hold", 9: "privilegeWithdrawn", 64: "disputeVerdict", 65: "legalOrder", 67: "providerWithdrawn", 68: "securityInvestigation",
	}
	suspendReasons = [...]int64{0, 6, 9, 65, 67, 68}
	revokeReasons  = [...]int64{0, 1, 3, 4, 5, 9, 65}
	decimal        = regexp.MustCompile(`^[0-9]+$`)
)

func reasonText(code int64) string {
	return fmt.Sprintf("%s (%d)", orText(reasons[code], "unnamed reason"), code)
}

func reasonFrom(raw json.RawMessage, fallback float64) (float64, error) {
	if len(raw) == 0 {
		return fallback, nil
	}
	if raw[0] != '"' {
		return strconv.ParseFloat(string(raw), 64)
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return 0, err
	}
	name = strings.TrimSpace(name)
	if decimal.MatchString(name) {
		return strconv.ParseFloat(name, 64)
	}
	for code, known := range reasons {
		if strings.EqualFold(known, name) {
			return float64(code), nil
		}
	}
	return 0, fmt.Errorf("Unknown reason %s: give a reason code or its name (Part 2 Appendix A).", quote(name))
}

func checkReason(reason float64, allowed []int64, a action) (int64, error) {
	if reason == 64 {
		return 0, errors.New("Reason 64 (disputeVerdict) belongs to Module-1. " + module1VerdictsOnly + ".")
	}
	for _, code := range allowed {
		if reason == float64(code) {
			return code, nil
		}
	}
	choices := make([]string, len(allowed))
	for i, code := range allowed {
		choices[i] = reasonText(code)
	}
	value, _ := json.Marshal(reason)
	return 0, fmt.Errorf("Reason %s is not allowed in a %s: use %s (Part 2 Appendix A).", value, a, strings.Join(choices, ", "))
}

type actorSpec struct {
	party  bool
	index  *whole
	role   string
	signer identity.Signer
}

func actorFrom(raw json.RawMessage) (actorSpec, error) {
	if len(raw) == 0 {
		return actorSpec{}, nil
	}
	if raw[0] == '"' {
		var label string
		if err := json.Unmarshal(raw, &label); err != nil {
			return actorSpec{}, err
		}
		if label != "controller" {
			return actorSpec{}, errors.New(`Give actor as "controller" or name the acting party.`)
		}
		return actorSpec{}, nil
	}
	var in struct {
		Role   string  `json:"role"`
		Index  *whole  `json:"party_index"`
		Signer *string `json:"signer"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return actorSpec{}, err
	}
	actor := actorSpec{party: true, index: in.Index, role: in.Role}
	if in.Signer != nil {
		if isModule1Ref(*in.Signer) {
			return actorSpec{}, errors.New(module1VerdictsOnly + ".")
		}
		signer, err := signerFrom(*in.Signer, "")
		if err != nil {
			return actorSpec{}, err
		}
		actor.signer = signer
	}
	return actor, nil
}

type acting struct {
	data   dp.PlutusData
	author identity.Signer
	text   string
}

func actingAs(record identity.Record, actor actorSpec, right string, w validity, signers *ledger.Signers) (acting, error) {
	if !actor.party {
		addKey(signers, record.Controller, "controller")
		return acting{p.Constr(0), controllerSet, "the controller"}, nil
	}
	var index int
	if actor.index == nil {
		if actor.role == "" || actor.signer.Type == "" {
			return acting{}, errors.New("Name the acting party by its index, or by its role and its signer.")
		}
		ref := partyRef{actor.role, actor.signer}
		index = slices.IndexFunc(record.Parties, ref.matches)
		if index < 0 {
			return acting{}, fmt.Errorf("The record has no %s.", ref.text())
		}
	} else {
		if *actor.index < 0 || int64(*actor.index) >= int64(len(record.Parties)) {
			return acting{}, noPartyIndex(record, *actor.index)
		}
		index = int(*actor.index)
	}
	party := record.Parties[index]
	if (actor.role != "" && actor.role != party.Role) || (actor.signer.Type != "" && !identity.SameSigner(actor.signer, party.Signer)) {
		return acting{}, fmt.Errorf("The party at index %d is the %s, not the party named.", index, partyText(party))
	}
	which := fmt.Sprintf("%s at index %d", partyText(party), index)
	if party.Signer.Type == "Script" {
		return acting{}, fmt.Errorf("The %s is Module-1. %s.", which, module1VerdictsOnly)
	}
	if !identity.HasRight(party.Rights, rightBits[right]) {
		return acting{}, fmt.Errorf("The %s has no %s right (it has %s).", which, right, rightsText(party.Rights))
	}
	if !identity.Covers(party, w.lo, w.hi) {
		return acting{}, fmt.Errorf("The %s %s.", which, notCovering(party, w))
	}
	addSigner(signers, party.Signer, record.Controller, fmt.Sprintf("acting party %d (%s)", index, party.Role))
	return acting{p.Constr(1, p.Int(int64(index))), party.Signer, "the " + which}, nil
}

func noPartyIndex(record identity.Record, index whole) error {
	return fmt.Errorf("The record has %s; there is no party at index %d.", plural(len(record.Parties), "party", "parties"), index)
}

func notCovering(party identity.Party, w validity) string {
	return fmt.Sprintf("does not cover the validity window %s to %s (not_before %s, not_after %s)", render.ISO(w.lo), render.ISO(w.hi), render.ISO(party.NotBefore), optionalTime(party.NotAfter, "none"))
}

func endSubagents(current identity.Entry, _ validity) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	epoch := record.SubagentEpoch
	record.SubagentEpoch++
	return spendPlan{action: bumpEpochAction, next: record, signers: controllerSigns(record),
		summary: fmt.Sprintf("subagent epoch %d to %d: every subagent created under epoch %d or earlier ends", epoch, record.SubagentEpoch, epoch),
	}, nil
}

type controllerInput struct {
	recordInput
	NewController string `json:"new_controller"`
}

func changeController(current identity.Entry, controller string) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	controller = strings.ToLower(controller)
	if controller == record.Controller {
		return spendPlan{}, errors.New("The new controller key is the current controller key, so nothing changes.")
	}
	signers := controllerSigns(record)
	addKey(&signers, controller, "new controller")
	cancelled := ""
	if record.PendingRecovery != nil {
		cancelled = "; the pending recovery is cancelled"
	}
	summary := fmt.Sprintf("controller key %s to %s; subagent epoch %d to %d, so every subagent created under epoch %d or earlier ends%s; holds stay",
		identity.KeyHash(record.Controller), identity.KeyHash(controller), record.SubagentEpoch, record.SubagentEpoch+1, record.SubagentEpoch, cancelled)
	record.Controller = controller
	record.SubagentEpoch++
	record.PendingRecovery = nil
	return spendPlan{action: changeControllerAction, next: record, signers: signers, summary: summary}, nil
}

type suspendInput struct {
	recordInput
	Actor  json.RawMessage `json:"actor"`
	Reason json.RawMessage `json:"reason"`
	Days   *whole          `json:"days"`
	Until  *whole          `json:"until"`
}

func planSuspend(current identity.Entry, w validity, actor actorSpec, reason float64, days, until *whole) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	code, err := checkReason(reason, suspendReasons[:], suspendAction)
	if err != nil {
		return spendPlan{}, err
	}
	if until != nil && days != nil {
		return spendPlan{}, errors.New("Give the end of the hold as until or as days, not both.")
	}
	if days != nil && *days < 1 {
		return spendPlan{}, errors.New("days must be a whole number of days, from 1 to 30.")
	}
	end := w.lo + monthMS
	if until != nil {
		end = int64(*until)
	} else if days != nil {
		end = w.lo + int64(*days)*dayMS
	}
	if end <= w.hi {
		return spendPlan{}, fmt.Errorf("A hold ends after the validity window, which ends at %s; %s is too early.", render.ISO(w.hi), render.ISO(end))
	}
	if end > w.lo+monthMS {
		return spendPlan{}, fmt.Errorf("A hold lasts at most 30 days from the start of the validity window: it must end at or before %s.", render.ISO(w.lo+monthMS))
	}
	record := current.Record
	var signers ledger.Signers
	act, err := actingAs(record, actor, "suspend", w, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	holds := identity.HoldsOf(record.Status)
	kept := identity.KeptHolds(holds, record.Parties, w.lo, act.author)
	fresh := identity.Hold{By: act.author, Reason: code, Since: w.lo, Until: end}
	record.Status = identity.Status{Type: "Suspended", Holds: append(kept, fresh)}
	return spendPlan{action: suspendAction, field: act.data, next: record, signers: signers, kept: kept,
		dropped: droppedHolds(holds, kept, w.lo, act.author, true),
		summary: fmt.Sprintf("%s puts a hold (%s) until %s; %s; status Suspended", act.text, reasonText(code), render.ISO(end), holdsStay(len(kept))),
	}, nil
}

func holdsStay(n int) string {
	if n == 1 {
		return "the hold of 1 other author stays"
	}
	return fmt.Sprintf("the holds of %d other authors stay", n)
}

func droppedHolds(holds, kept []identity.Hold, lo int64, author identity.Signer, replace bool) []droppedHold {
	var dropped []droppedHold
	for _, hold := range holds {
		if slices.Contains(kept, hold) {
			continue
		}
		why := "its author is no longer a party of the record"
		if identity.SameSigner(hold.By, author) {
			why = "its author lifts it"
			if replace {
				why = "the new hold of the same author replaces it"
			}
		} else if hold.Until <= lo {
			why = "it ended at " + render.ISO(hold.Until)
		}
		dropped = append(dropped, droppedHold{hold, why})
	}
	return dropped
}

type unsuspendInput struct {
	recordInput
	Author *string `json:"author"`
}

func unsuspendAuthor(input *string) (identity.Signer, error) {
	if input == nil {
		return controllerSet, nil
	}
	if isModule1Ref(*input) {
		return identity.Signer{}, errors.New("Module-1 never lifts its holds: a Module-1 hold ends only at its until. " + module1VerdictsOnly + ".")
	}
	return signerFrom(*input, "")
}

func planUnsuspend(current identity.Entry, w validity, author identity.Signer) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	if author.Type == "Script" {
		return spendPlan{}, errors.New("Module-1 never lifts its holds: a Module-1 hold ends only at its until (Part 2 Section 3.8). " + module1VerdictsOnly + ".")
	}
	record := current.Record
	holds := identity.HoldsOf(record.Status)
	if len(holds) == 0 {
		return spendPlan{}, fmt.Errorf("%s has no holds (status %s), so there is nothing to lift.", did(current.ID), record.Status.Type)
	}
	if !slices.ContainsFunc(holds, func(h identity.Hold) bool { return identity.SameSigner(h.By, author) }) {
		authors := make([]string, len(holds))
		for i, h := range holds {
			authors[i] = identity.SignerText(h.By)
		}
		return spendPlan{}, fmt.Errorf("%s has no hold by %s; its holds are by %s.", did(current.ID), identity.SignerText(author), strings.Join(authors, ", "))
	}
	kept := identity.KeptHolds(holds, record.Parties, w.lo, author)
	record.Status = identity.Status{Type: "Active"}
	outcome := "no hold remains, so the status is Active"
	if len(kept) > 0 {
		record.Status = identity.Status{Type: "Suspended", Holds: kept}
		outcome = holdsStay(len(kept)) + ", so the status stays Suspended"
	}
	var signers ledger.Signers
	addSigner(&signers, author, record.Controller, "author of the hold")
	return spendPlan{action: unsuspendAction, field: identity.SignerData(author), next: record, signers: signers, author: author,
		kept: kept, dropped: droppedHolds(holds, kept, w.lo, author, false), summary: "the hold by " + identity.SignerText(author) + " ends; " + outcome,
	}, nil
}

type revokeInput struct {
	recordInput
	Actor       json.RawMessage `json:"actor"`
	Reason      json.RawMessage `json:"reason"`
	InvalidFrom *whole          `json:"invalid_from"`
	Successor   *string         `json:"successor"`
}

type retireInput struct {
	recordInput
	Successor   *string `json:"successor"`
	TakeDeposit bool    `json:"take_deposit"`
}

type successorInput struct {
	recordInput
	Successor string `json:"successor"`
}

func (b *builder) successorFor(id, successor string, signers *ledger.Signers) ([]common.Utxo, error) {
	if successor == "" {
		return nil, nil
	}
	if id == successor {
		return nil, errors.New("A record cannot name itself as its successor.")
	}
	entry, err := identity.Require(b.ctx, b.node, b.deployment, successor, "successor record")
	if err != nil {
		return nil, err
	}
	if identity.Terminal(entry.Record.Status) {
		return nil, fmt.Errorf("The successor %s has ended (%s); a successor is a live record.", did(successor), entry.Record.Status.Type)
	}
	if entry.Record.Lineage.Type != "Root" {
		return nil, fmt.Errorf("The successor %s is a subagent; a successor is an independent agent (lineage Root).", did(successor))
	}
	addKey(signers, entry.Record.Controller, "controller of the successor "+did(successor))
	return []common.Utxo{entry.UTxO}, nil
}

func (b *builder) planRevoke(current identity.Entry, w validity, actor actorSpec, reason float64, invalidFrom *int64, successor string) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	code, err := checkReason(reason, revokeReasons[:], revokeAction)
	if err != nil {
		return spendPlan{}, err
	}
	if invalidFrom == nil && code == 1 {
		return spendPlan{}, errors.New("A keyCompromise revocation (reason 1) needs invalid_from: the time from which signatures by the keys of the record are invalid.")
	}
	record := current.Record
	lowest := record.CreatedAt - 3_600_000
	if invalidFrom != nil && (*invalidFrom < lowest || *invalidFrom > w.lo) {
		return spendPlan{}, fmt.Errorf("invalid_from must lie between %s, one hour before created_at (%s, the end of the validity window of the transaction that created the record), and the start of the validity window (%s).", render.ISO(lowest), render.ISO(record.CreatedAt), render.ISO(w.lo))
	}
	var signers ledger.Signers
	act, err := actingAs(record, actor, "revoke", w, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	if successor != "" && actor.party {
		return spendPlan{}, errors.New("Only the controller names a successor: a party revokes without one, and the controller can name one later with SetSuccessor.")
	}
	refs, err := b.successorFor(current.ID, successor, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	status := identity.Status{Type: "Revoked", By: act.author, Reason: code, At: w.lo, InvalidFrom: invalidFrom, Successor: successor}
	summary := fmt.Sprintf("%s revokes the record for good (%s)", act.text, reasonText(code))
	if invalidFrom != nil {
		summary += "; signatures from " + render.ISO(*invalidFrom) + " on are invalid"
	}
	if successor != "" {
		summary += "; successor " + did(successor)
	}
	return spendPlan{action: revokeAction, field: act.data, next: identity.Tombstone(record, status), signers: signers, refs: refs,
		summary: summary + "; the record becomes a tombstone",
	}, nil
}

func (b *builder) planRetire(current identity.Entry, w validity, successor string, take bool) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	signers := controllerSigns(current.Record)
	refs, err := b.successorFor(current.ID, successor, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	summary := "the controller retires the record for good"
	if successor != "" {
		summary += "; successor " + did(successor)
	}
	summary += "; the record becomes a tombstone"
	if take {
		summary += " that keeps only the ledger minimum"
	}
	status := identity.Status{Type: "Retired", At: w.lo, Successor: successor}
	return spendPlan{action: retireAction, next: identity.Tombstone(current.Record, status), signers: signers, refs: refs, minOnly: take, summary: summary}, nil
}

func reclaim(current identity.Entry, _ validity) (spendPlan, error) {
	if !identity.Terminal(current.Record.Status) {
		return spendPlan{}, fmt.Errorf("%s is live (%s): Reclaim applies only to a record that has ended (Revoked or Retired). A Retire with take_deposit ends the record and returns the deposit in one transaction.", did(current.ID), current.Record.Status.Type)
	}
	return spendPlan{action: reclaimAction, next: current.Record, signers: controllerSigns(current.Record), minOnly: true,
		summary: "the controller takes back the AP3X of the tombstone above the ledger minimum; the tombstone stays",
	}, nil
}

func (b *builder) setSuccessor(current identity.Entry, successor string) (spendPlan, error) {
	record := current.Record
	if !identity.Terminal(record.Status) {
		return spendPlan{}, fmt.Errorf("%s is live (%s): SetSuccessor applies only to a record that has ended. Name the successor in the Revoke or the Retire.", did(current.ID), record.Status.Type)
	}
	if record.Status.Successor != "" {
		return spendPlan{}, fmt.Errorf("%s already names the successor %s; a record names its successor once.", did(current.ID), did(record.Status.Successor))
	}
	signers := controllerSigns(record)
	refs, err := b.successorFor(current.ID, successor, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	record.Status.Successor = successor
	return spendPlan{action: setSuccessorAction, next: record, signers: signers, refs: refs,
		summary: fmt.Sprintf("the %s record names %s as its successor", record.Status.Type, did(successor)),
	}, nil
}
