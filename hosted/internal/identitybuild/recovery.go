package identitybuild

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	dp "github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

type guardianRef struct {
	index *whole
	hash  string
}

func (g *guardianRef) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &g.hash)
	}
	return json.Unmarshal(raw, &g.index)
}

type recoveryInput struct {
	recordInput
	Guardians []guardianRef `json:"guardians"`
}

type recoveryStartInput struct {
	recoveryInput
	NewController string `json:"new_controller"`
}

func actingGuardians(record identity.Record, refs []guardianRef, w validity, signers *ledger.Signers) ([]int, error) {
	indices := make([]int, 0, len(refs))
	for _, ref := range refs {
		var index int
		if ref.index != nil {
			if *ref.index < 0 || int64(*ref.index) >= int64(len(record.Parties)) {
				return nil, noPartyIndex(record, *ref.index)
			}
			index = int(*ref.index)
		} else {
			hash := strings.ToLower(strings.TrimSpace(ref.hash))
			index = slices.IndexFunc(record.Parties, func(p identity.Party) bool {
				return p.Role == "Guardian" && p.Signer.Type == "KeyHash" && p.Signer.Hash == hash
			})
			if index < 0 {
				return nil, fmt.Errorf("The record has no Guardian Party with the key hash %s.", hash)
			}
		}
		party := record.Parties[index]
		which := fmt.Sprintf("The %s at index %d", partyText(party), index)
		if party.Role != "Guardian" {
			return nil, fmt.Errorf("%s is not a guardian.", which)
		}
		if !identity.HasRight(party.Rights, recoverRight) {
			return nil, fmt.Errorf("%s has no recover right.", which)
		}
		if !identity.Covers(party, w.lo, w.hi) {
			return nil, fmt.Errorf("%s %s.", which, notCovering(party, w))
		}
		if slices.ContainsFunc(indices, func(i int) bool { return identity.SameSigner(record.Parties[i].Signer, party.Signer) }) {
			return nil, fmt.Errorf("%s is named twice; each guardian counts once.", which)
		}
		indices = append(indices, index)
		addSigner(signers, party.Signer, record.Controller, fmt.Sprintf("guardian (party index %d)", index))
	}
	if int64(len(indices)) < record.GuardianThreshold {
		eligible := 0
		for _, party := range record.Parties {
			if identity.EligibleGuardian(party, w.lo, w.hi) {
				eligible++
			}
		}
		return nil, fmt.Errorf("The record needs %s to act together; %d named, and %d of its guardians cover the validity window.", plural(record.GuardianThreshold, "guardian", "guardians"), len(indices), eligible)
	}
	return indices, nil
}

func guardianData(guardians []int) dp.PlutusData {
	indices := make([]dp.PlutusData, len(guardians))
	for i, guardian := range guardians {
		indices[i] = p.Int(int64(guardian))
	}
	return p.List(indices...)
}

func recoveryStart(current identity.Entry, w validity, newController string, refs []guardianRef) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	if record.GuardianThreshold < 1 {
		return spendPlan{}, fmt.Errorf("%s has a guardian threshold of 0, so recovery is off; the controller sets a threshold with an update first.", did(current.ID))
	}
	if pending := record.PendingRecovery; pending != nil {
		return spendPlan{}, fmt.Errorf("A recovery to the controller key %s is already pending (it can complete from %s); cancel or complete it first.", identity.KeyHash(pending.NewController), render.ISO(pending.EffectiveAfter))
	}
	var signers ledger.Signers
	guardians, err := actingGuardians(record, refs, w, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	newController = strings.ToLower(newController)
	addKey(&signers, newController, "new controller")
	effectiveAfter := w.hi + weekMS
	record.PendingRecovery = &identity.PendingRecovery{NewController: newController, EffectiveAfter: effectiveAfter}
	return spendPlan{action: recoverInitAction, field: guardianData(guardians), next: record, signers: signers, guardians: guardians,
		summary: fmt.Sprintf("%s start a recovery to the controller key %s; anybody can complete it from %s. Until then the guardians can cancel it, and the controller ends it with a controller change or a guardian threshold of 0",
			plural(len(guardians), "guardian", "guardians"), identity.KeyHash(newController), render.ISO(effectiveAfter)),
	}, nil
}

func recoveryCancel(current identity.Entry, w validity, refs []guardianRef) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	pending := record.PendingRecovery
	if pending == nil {
		return spendPlan{}, fmt.Errorf("%s has no pending recovery to cancel.", did(current.ID))
	}
	var signers ledger.Signers
	guardians, err := actingGuardians(record, refs, w, &signers)
	if err != nil {
		return spendPlan{}, err
	}
	record.PendingRecovery = nil
	return spendPlan{action: recoverCancelAction, field: guardianData(guardians), next: record, signers: signers, guardians: guardians,
		summary: fmt.Sprintf("%s cancel the recovery to the controller key %s", plural(len(guardians), "guardian", "guardians"), identity.KeyHash(pending.NewController)),
	}, nil
}

func recoveryComplete(current identity.Entry, w validity) (spendPlan, error) {
	if err := requireLive(current); err != nil {
		return spendPlan{}, err
	}
	record := current.Record
	pending := record.PendingRecovery
	if pending == nil {
		return spendPlan{}, fmt.Errorf("%s has no pending recovery to complete.", did(current.ID))
	}
	hash := identity.KeyHash(pending.NewController)
	if pending.EffectiveAfter > w.lo {
		return spendPlan{}, fmt.Errorf("The recovery to the controller key %s opens at %s. The validity window must start at or after that time, so build it at or after %s.", hash, render.ISO(pending.EffectiveAfter), render.ISO(pending.EffectiveAfter+60_000))
	}
	epoch := record.SubagentEpoch
	record.Controller = pending.NewController
	record.PendingRecovery = nil
	record.SubagentEpoch++
	return spendPlan{action: recoverFinalizeAction, next: record,
		summary: fmt.Sprintf("the controller key becomes %s; subagent epoch %d to %d, so every subagent created under epoch %d or earlier ends", hash, epoch, record.SubagentEpoch, epoch),
	}, nil
}
