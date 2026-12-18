package identitybuild

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

type partyChangeInput struct {
	partyRefInput
	Organisation nullable[string] `json:"organisation"`
	NotBefore    *whole           `json:"not_before"`
	NotAfter     nullable[whole]  `json:"not_after"`
	Rights       *[]string        `json:"rights"`
	RemovalAfter nullable[whole]  `json:"removal_after"`
}

type noticeInput struct {
	partyRefInput
	RemovalAfter *whole `json:"removal_after"`
}

type updateInput struct {
	recordInput
	profileInput
	AddKeys           []keyInput         `json:"add_keys"`
	RemoveKeys        []string           `json:"remove_keys"`
	AddParties        []partyInput       `json:"add_parties"`
	ChangeParties     []partyChangeInput `json:"change_parties"`
	RemoveParties     []partyRefInput    `json:"remove_parties"`
	AnnounceRemoval   []noticeInput      `json:"announce_party_removal"`
	GuardianThreshold *whole             `json:"guardian_threshold"`
	Deposit           *float64           `json:"deposit"`
}

type partyChange struct {
	partyRef
	input partyChangeInput
}

type notice struct {
	partyRef
	removalAfter *int64
}

type updateSpec struct {
	profileInput
	addKeys           []identity.Key
	removeKeys        []string
	addParties        []partySpec
	changeParties     []partyChange
	removeParties     []partyRef
	announceRemoval   []notice
	guardianThreshold *int64
	deposit           *int64
}

func (b *builder) buildUpdate(input updateInput) (spendResult, error) {
	namesM1 := func(ref partyRefInput) bool { return isModule1Ref(ref.Signer) }
	if slices.ContainsFunc(input.AddParties, func(p partyInput) bool { return namesM1(p.partyRefInput) }) ||
		slices.ContainsFunc(input.ChangeParties, func(p partyChangeInput) bool { return namesM1(p.partyRefInput) }) ||
		slices.ContainsFunc(input.RemoveParties, namesM1) ||
		slices.ContainsFunc(input.AnnounceRemoval, func(p noticeInput) bool { return namesM1(p.partyRefInput) }) {
		if err := b.requireConfig(); err != nil {
			return spendResult{}, err
		}
	}
	spec := updateSpec{profileInput: input.profileInput, addKeys: keysFrom(input.AddKeys), removeKeys: input.RemoveKeys, guardianThreshold: (*int64)(input.GuardianThreshold)}
	var err error
	spec.addParties, err = partiesFrom(input.AddParties, b.m1)
	if err != nil {
		return spendResult{}, err
	}
	for _, change := range input.ChangeParties {
		ref, err := partyReference(change.partyRefInput, b.m1)
		if err != nil {
			return spendResult{}, err
		}
		spec.changeParties = append(spec.changeParties, partyChange{ref, change})
	}
	for _, remove := range input.RemoveParties {
		ref, err := partyReference(remove, b.m1)
		if err != nil {
			return spendResult{}, err
		}
		spec.removeParties = append(spec.removeParties, ref)
	}
	for _, announced := range input.AnnounceRemoval {
		ref, err := partyReference(announced.partyRefInput, b.m1)
		if err != nil {
			return spendResult{}, err
		}
		spec.announceRemoval = append(spec.announceRemoval, notice{ref, (*int64)(announced.RemovalAfter)})
	}
	spec.deposit, err = depositOf(input.Deposit)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(input.recordInput, func(current identity.Entry, w validity) (spendPlan, error) {
		return planUpdate(current, w, spec)
	})
}

func planUpdate(current identity.Entry, w validity, spec updateSpec) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	next := record
	signers := controllerSigns(record)
	var changes, areas []string
	if changeProfile(&next, spec.profileInput, &changes) {
		areas = append(areas, "the profile")
	}
	if len(spec.removeKeys)+len(spec.addKeys) > 0 {
		keys, err := changeKeys(record.Keys, spec, &signers, &changes)
		if err != nil {
			return spendPlan{}, err
		}
		next.Keys = keys
		areas = append(areas, "the keys")
	}
	var appoint, partiesChanged bool
	if len(spec.announceRemoval)+len(spec.changeParties)+len(spec.removeParties)+len(spec.addParties) > 0 {
		parties, err := changeParties(record, w, spec, &signers, &changes)
		if err != nil {
			return spendPlan{}, err
		}
		next.Parties = parties
		appoint = appointsModule1(record.Parties, parties)
		if appoint {
			if err := checkConsent(record.Parties, parties, w.lo); err != nil {
				return spendPlan{}, err
			}
		}
		partiesChanged = !slices.EqualFunc(record.Parties, parties, sameParty)
		if partiesChanged {
			areas = append(areas, "the parties")
		}
	}
	if spec.guardianThreshold != nil {
		next.GuardianThreshold = *spec.guardianThreshold
	}
	threshold, thresholdChanged := next.GuardianThreshold, next.GuardianThreshold != record.GuardianThreshold
	if thresholdChanged {
		changes = append(changes, fmt.Sprintf("guardian threshold %d to %d", record.GuardianThreshold, threshold))
		areas = append(areas, "the guardian threshold")
	}
	if threshold == 0 && next.PendingRecovery != nil {
		changes = append(changes, fmt.Sprintf("the pending recovery to the controller key %s is cancelled (threshold 0)", identity.KeyHash(next.PendingRecovery.NewController)))
		next.PendingRecovery = nil
	}
	if (partiesChanged || thresholdChanged) && !identity.GuardianBound(next, w.hi) {
		guardians := 0
		for _, q := range next.Parties {
			if q.Role == "Guardian" && identity.HasRight(q.Rights, recoverRight) && (q.NotAfter == nil || *q.NotAfter >= w.hi) {
				guardians++
			}
		}
		tip := "lower guardian_threshold in the same update"
		if thresholdChanged {
			tip = "choose a lower threshold or appoint more guardians"
		}
		return spendPlan{}, fmt.Errorf("The guardian threshold %d is above the %s with the recover right whose period has not ended by the end of the window (Part 2 Section 3.6): %s.", threshold, plural(guardians, "Guardian Party", "Guardian Parties"), tip)
	}
	if spec.deposit != nil && *spec.deposit != current.UTxO.Output.Amount().Int64() {
		if *spec.deposit < minRecord {
			return spendPlan{}, errors.New("A live record keeps at least 10 AP3X.")
		}
		changes = append(changes, fmt.Sprintf("the record holds %s AP3X instead of %s AP3X", render.Units(*spec.deposit), render.Units(current.UTxO.Output.Amount().Int64())))
		areas = append(areas, "the AP3X of the record")
	}
	if len(changes) == 0 {
		return spendPlan{}, errors.New("The update changes nothing: give at least one field to change.")
	}
	notes := []string{}
	if !identity.Accountable(next, w.lo, w.hi) {
		notes = append(notes, "no Accountable Party covers the validity window after this update, so the agent counts as suspended (unaccountable) until one does")
	}
	return spendPlan{
		action: updateAction, next: next, signers: signers, deposit: spec.deposit, appoint: appoint, changes: changes, notes: notes,
		summary: "the controller updates " + strings.Join(areas, ", ") + ": " + plural(len(changes), "change", "changes"),
	}, nil
}

func shown(value string) string { return quote(textOf(value, "0x"+value)) }

func showCapabilities(values []string) string {
	var text strings.Builder
	text.WriteByte('[')
	for i, value := range values {
		if i > 0 {
			text.WriteString(", ")
		}
		text.WriteString(shown(value))
	}
	text.WriteByte(']')
	return text.String()
}

func changeProfile(record *identity.Record, in profileInput, changes *[]string) bool {
	before := len(*changes)
	for _, f := range in.stringsOf(record) {
		if f.input == nil {
			continue
		}
		value := textHex(*f.input)
		if value == *f.value {
			continue
		}
		if f.name == "description" {
			*changes = append(*changes, fmt.Sprintf("description replaced (%d bytes)", len(value)/2))
		} else {
			*changes = append(*changes, f.name+" "+shown(*f.value)+" to "+shown(value))
		}
		*f.value = value
	}
	if in.Capabilities != nil {
		caps := capabilitiesOf(*in.Capabilities)
		if !slices.Equal(caps, record.Capabilities) {
			*changes = append(*changes, "capabilities "+showCapabilities(record.Capabilities)+" to "+showCapabilities(caps))
			record.Capabilities = caps
		}
	}
	return len(*changes) > before
}

func changeKeys(old []identity.Key, spec updateSpec, signers *ledger.Signers, changes *[]string) ([]identity.Key, error) {
	keys := slices.Clone(old)
	for _, ref := range spec.removeKeys {
		target := strings.ToLower(strings.TrimSpace(ref))
		index := slices.IndexFunc(keys, func(k identity.Key) bool { return k.Key == target || identity.KeyHash(k.Key) == target })
		if index < 0 {
			return nil, fmt.Errorf("The record lists no key %s (a public key or a key hash), so it cannot leave.", target)
		}
		*changes = append(*changes, "key "+identity.KeyHash(keys[index].Key)+" leaves")
		keys = slices.Delete(keys, index, index+1)
	}
	for _, key := range spec.addKeys {
		hash := identity.KeyHash(key.Key)
		if slices.ContainsFunc(old, func(k identity.Key) bool { return k.Key == key.Key }) {
			return nil, fmt.Errorf("Key %s is already listed. A kept key keeps its type, purposes and proof: to change them, remove the key in one update and add it again in a later one.", hash)
		}
		keys = append(keys, key)
		if key.KeyType == "Ed25519" {
			signers.Add(hash, "new key "+hash)
		}
		purposes := presentNames(key.Purposes, purposeBits, "authentication", "assertion", "transaction", "delegation")
		*changes = append(*changes, fmt.Sprintf("key %s joins (%s: %s)", hash, key.KeyType, orText(strings.Join(purposes, ", "), "no purpose")))
	}
	return keys, nil
}

func changeParties(record identity.Record, w validity, spec updateSpec, signers *ledger.Signers, changes *[]string) ([]identity.Party, error) {
	parties := slices.Clone(record.Parties)
	named, removed := make([]bool, len(parties)), make([]bool, len(parties))
	indexOf := func(ref partyRef, verb string) (int, error) {
		index := slices.IndexFunc(record.Parties, ref.matches)
		if index < 0 {
			return 0, fmt.Errorf("The record has no %s, so this update cannot %s it.", ref.text(), verb)
		}
		if named[index] {
			return 0, fmt.Errorf("The %s is named twice in this update; name each party once.", ref.text())
		}
		named[index] = true
		return index, nil
	}
	for _, notice := range spec.announceRemoval {
		index, err := indexOf(notice.partyRef, "announce the removal of")
		if err != nil {
			return nil, err
		}
		party := &parties[index]
		if party.RemovalAfter != nil {
			return nil, fmt.Errorf("The removal of the %s is already announced for %s: remove it after that time, or let the party sign a change.", partyText(*party), render.ISO(*party.RemovalAfter))
		}
		earliest := w.hi + weekMS
		removal := earliest
		if notice.removalAfter != nil {
			removal = *notice.removalAfter
		}
		if removal < earliest {
			return nil, fmt.Errorf("A removal notice gives the party at least 7 days from the end of the validity window: removal_after must be at or after %s.", render.ISO(earliest))
		}
		party.RemovalAfter = &removal
		*changes = append(*changes, fmt.Sprintf("the removal of the %s is announced for %s (the party does not sign)", partyText(*party), render.ISO(removal)))
	}
	for _, change := range spec.changeParties {
		index, err := indexOf(change.partyRef, "change")
		if err != nil {
			return nil, err
		}
		old := parties[index]
		if old.Signer.Type == "Script" {
			return nil, fmt.Errorf("The %s is Module-1, which consents only to its own appointment, never to a change (Part 2 Section 3.8). Announce its removal, remove it after 7 days, and appoint it again.", partyText(old))
		}
		next := change.input.apply(old)
		if sameParty(old, next) {
			return nil, fmt.Errorf("The change of the %s changes nothing.", partyText(old))
		}
		parties[index] = next
		addSigner(signers, old.Signer, record.Controller, "changed party ("+old.Role+")")
		*changes = append(*changes, fmt.Sprintf("the %s changes: %s (the party signs)", partyText(old), partyDiff(old, next)))
	}
	for _, ref := range spec.removeParties {
		index, err := indexOf(ref, "remove")
		if err != nil {
			return nil, err
		}
		party := parties[index]
		end := party.RemovalAfter
		if end != nil && *end <= w.lo {
			*changes = append(*changes, fmt.Sprintf("the %s leaves (its removal notice ended at %s)", partyText(party), render.ISO(*end)))
		} else {
			if party.Signer.Type == "Script" {
				tip := "announce the removal of the Module-1 party first, then remove it after 7 days"
				if end != nil {
					tip = "its removal notice ends at " + render.ISO(*end) + "; remove it once the validity window starts at or after that time"
				}
				return nil, fmt.Errorf("Module-1 never consents to its own early removal (Part 2 Section 3.8): %s.", tip)
			}
			addSigner(signers, party.Signer, record.Controller, "removed party ("+party.Role+")")
			*changes = append(*changes, fmt.Sprintf("the %s leaves (the party signs)", partyText(party)))
		}
		removed[index] = true
	}
	next := parties[:0]
	for i, party := range parties {
		if !removed[i] {
			next = append(next, party)
		}
	}
	for _, spec := range spec.addParties {
		party := spec.at(w.lo)
		if slices.ContainsFunc(record.Parties, (partyRef{party.Role, party.Signer}).matches) {
			return nil, fmt.Errorf("The %s is already a party of the record; change it with a party change instead.", partyText(party))
		}
		next = append(next, party)
		addSigner(signers, party.Signer, record.Controller, "new party ("+party.Role+")")
		approval := "the party signs"
		if party.Signer.Type == "Script" {
			approval = "Module-1 consents through its withdrawal"
		}
		*changes = append(*changes, fmt.Sprintf("the %s joins with %s (%s)", partyText(party), rightsText(party.Rights), approval))
	}
	return next, nil
}

func (p partyChangeInput) apply(party identity.Party) identity.Party {
	if p.Organisation.set {
		party.Organisation = mapText(p.Organisation.value, textHex)
	}
	if p.NotBefore != nil {
		party.NotBefore = int64(*p.NotBefore)
	}
	if p.NotAfter.set {
		party.NotAfter = (*int64)(p.NotAfter.value)
	}
	if p.Rights != nil {
		party.Rights = mask(*p.Rights, rightBits)
	}
	if p.RemovalAfter.set {
		party.RemovalAfter = (*int64)(p.RemovalAfter.value)
	}
	return party
}

func optionalTime(t *int64, fallback string) string {
	if t == nil {
		return fallback
	}
	return render.ISO(*t)
}

func partyDiff(before, after identity.Party) string {
	var diffs []string
	if !equalOptional(before.Organisation, after.Organisation) {
		text := func(s *string) string {
			if s == nil {
				return "none"
			}
			return shown(*s)
		}
		diffs = append(diffs, "organisation "+text(before.Organisation)+" to "+text(after.Organisation))
	}
	if before.NotBefore != after.NotBefore {
		diffs = append(diffs, "not_before "+render.ISO(before.NotBefore)+" to "+render.ISO(after.NotBefore))
	}
	if !equalOptional(before.NotAfter, after.NotAfter) {
		diffs = append(diffs, "not_after "+optionalTime(before.NotAfter, "none")+" to "+optionalTime(after.NotAfter, "none"))
	}
	if before.Rights != after.Rights {
		diffs = append(diffs, "rights "+rightsText(before.Rights)+" to "+rightsText(after.Rights))
	}
	if !equalOptional(before.RemovalAfter, after.RemovalAfter) {
		diffs = append(diffs, "removal_after "+optionalTime(before.RemovalAfter, "none")+" to "+optionalTime(after.RemovalAfter, "none"))
	}
	return strings.Join(diffs, ", ")
}
