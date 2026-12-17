package identitybuild

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

type registerInput struct {
	newInput
	Parent *string `json:"parent"`
}

type builtResult struct {
	tx      ledger.Build
	signers ledger.Signers
}

type createResult struct {
	builtResult
	id, seed string
	index    int
	deposit  int64
	record   identity.Record
}

func (b *builder) setupNew(input newInput) ([]partySpec, error) {
	for _, party := range input.Parties {
		if isModule1Ref(party.Signer) {
			if err := b.requireConfig(); err != nil {
				return nil, err
			}
			break
		}
	}
	return partiesFrom(input.Parties, b.m1)
}

func creationDeposit(input *float64) (int64, error) {
	deposit, err := depositOf(input)
	if err != nil {
		return 0, err
	}
	if deposit == nil {
		return minRecord, nil
	}
	if *deposit < minRecord {
		return 0, errors.New("A live record locks at least 10 AP3X.")
	}
	return *deposit, nil
}

func (b *builder) newRecord(record *identity.Record, in newInput, parties []partySpec, signers *ledger.Signers) error {
	record.Controller = strings.ToLower(in.Controller)
	record.Keys = keysFrom(in.Keys)
	record.Parties = make([]identity.Party, len(parties))
	for i, party := range parties {
		record.Parties[i] = party.at(b.window.lo)
	}
	record.GuardianThreshold = int64(in.GuardianThreshold)
	record.CreatedAt = b.window.hi
	record.Status = identity.Status{Type: "Active"}
	if err := refuseInvalid(*record, b.m1); err != nil {
		return err
	}
	if !identity.Accountable(*record, b.window.lo, b.window.hi) {
		return errors.New("A new record needs an Accountable Party that covers the validity window (not_before at or before its start, no not_after before its end).")
	}
	if !identity.GuardianBound(*record, b.window.hi) {
		return errors.New("The guardian threshold is above the number of guardians with the recover right.")
	}
	if err := checkConsent(nil, record.Parties, b.window.lo); err != nil {
		return err
	}
	addKey(signers, record.Controller, "controller")
	for i, key := range record.Keys {
		if key.KeyType == "Ed25519" {
			addKey(signers, key.Key, fmt.Sprintf("listed key %d", i+1))
		}
	}
	for i, party := range record.Parties {
		addSigner(signers, party.Signer, record.Controller, fmt.Sprintf("party %d (%s)", i+1, party.Role))
	}
	return nil
}

func containsModule1(parties []identity.Party) bool {
	return slices.ContainsFunc(parties, func(party identity.Party) bool { return party.Signer.Type == "Script" })
}

func appointsModule1(old, next []identity.Party) bool {
	for _, party := range next {
		if party.Signer.Type == "Script" && !slices.ContainsFunc(old, (partyRef{party.Role, party.Signer}).matches) {
			return true
		}
	}
	return false
}

func equalOptional[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func sameParty(a, b identity.Party) bool {
	return a.Role == b.Role && identity.SameSigner(a.Signer, b.Signer) && equalOptional(a.Organisation, b.Organisation) &&
		a.NotBefore == b.NotBefore && equalOptional(a.NotAfter, b.NotAfter) && a.Rights == b.Rights && equalOptional(a.RemovalAfter, b.RemovalAfter)
}

// Module-1 approves a new appointment, not a change or removal of one it already has.
func checkConsent(old, next []identity.Party, lo int64) error {
	var problems []string
	for _, party := range next {
		if party.Signer.Type != "Script" || slices.ContainsFunc(old, (partyRef{party.Role, party.Signer}).matches) {
			continue
		}
		if party.Role != "Accountable" && party.Role != "Responsible" {
			problems = append(problems, fmt.Sprintf("Module-1 can be only an Accountable or Responsible Party, not a %s Party", party.Role))
		} else if party.Rights != maxRights[party.Role] {
			problems = append(problems, fmt.Sprintf("a Module-1 %s Party has the highest rights of its role (%s)", party.Role, rightsText(maxRights[party.Role])))
		}
		if party.NotBefore > lo {
			problems = append(problems, "its not_before must be at or before the start of the validity window")
		}
		if party.NotAfter != nil {
			problems = append(problems, "it takes no not_after")
		}
		if party.RemovalAfter != nil {
			problems = append(problems, "it takes no removal_after")
		}
	}
	for _, party := range old {
		if party.Signer.Type == "Script" && !slices.ContainsFunc(next, func(n identity.Party) bool { return sameParty(party, n) }) {
			problems = append(problems, fmt.Sprintf("the %s that the record already has must stay unchanged in the same transaction", partyText(party)))
		}
	}
	if len(problems) != 0 {
		return fmt.Errorf("Module-1 would not consent to this appointment: %s (Part 2 Section 3.8).", strings.Join(problems, "; "))
	}
	return nil
}

func (b *builder) buildRegister(in registerInput) (createResult, error) {
	parties, err := b.setupNew(in.newInput)
	if err != nil {
		return createResult{}, err
	}
	if err := b.open(in.buildInput); err != nil {
		return createResult{}, err
	}
	requested, err := creationDeposit(in.Deposit)
	if err != nil {
		return createResult{}, err
	}
	parentID, err := optionalID(in.Parent)
	if err != nil {
		return createResult{}, err
	}
	ref, err := b.identityReference()
	if err != nil {
		return createResult{}, err
	}
	refs := []common.Utxo{ref}
	record := identity.Record{Lineage: identity.Lineage{Type: "Root"}}
	in.profileInput.apply(&record)
	var parent identity.Entry
	if parentID != "" {
		line, err := identity.WithAncestors(b.ctx, b.node, b.deployment, parentID, "parent record")
		if err != nil {
			return createResult{}, err
		}
		parent = line[0]
		status, err := identity.Effective(parent.Record, identity.ByID(line[1:]), b.window.lo, b.window.hi)
		if err != nil {
			return createResult{}, err
		}
		if status != "Active" {
			return createResult{}, fmt.Errorf("The parent %s is %s; only an Active parent can start a subagent.", did(parentID), status)
		}
		if depth := parent.Record.Lineage.Depth; depth >= maxDepth {
			return createResult{}, fmt.Errorf("The parent %s is at depth %d; a subagent can be at most %d levels deep.", did(parentID), depth, maxDepth)
		}
		record.Lineage = identity.Lineage{Type: "Subagent", Parent: parentID, ParentEpoch: parent.Record.SubagentEpoch, Depth: parent.Record.Lineage.Depth + 1}
		for _, entry := range line {
			refs = append(refs, entry.UTxO)
		}
	}
	seed, err := ledger.Seed(b.chain.Wallet)
	if err != nil {
		return createResult{}, err
	}
	outRef := ledger.Ref(seed)
	id := ledger.IdentifierFromSeed(seed)
	var signers ledger.Signers
	if err := b.newRecord(&record, in.newInput, parties, &signers); err != nil {
		return createResult{}, err
	}
	if parentID != "" {
		addKey(&signers, parent.Record.Controller, "controller of the parent "+did(parentID))
	}
	payment, err := b.recordPayment(record, id, requested)
	if err != nil {
		return createResult{}, err
	}
	seedData, err := p.OutRef(outRef)
	if err != nil {
		return createResult{}, err
	}
	redeemer, err := datumOf(p.Constr(0, seedData))
	if err != nil {
		return createResult{}, err
	}
	tx, err := b.transaction(refs, false, containsModule1(record.Parties))
	if err != nil {
		return createResult{}, err
	}
	tx.AddSeed(seed)
	tx.AddPayment(payment)
	tx.Issue(payment.Units[0], redeemer)
	built, outputs, err := b.finish(tx, &signers)
	if err != nil {
		return createResult{}, err
	}
	index, deposit, err := recordOutput(outputs, payment)
	return createResult{builtResult{built, signers}, id, outRef, index, deposit, record}, err
}
