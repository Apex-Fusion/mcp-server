package identitybuild

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
)

func TestIdentityRegistrationWithOnlyTheSeed(t *testing.T) {
	b, f := fixtureBuilder(t)
	f.outputs = slices.Delete(f.outputs, 1, 2) // The 1,000 AP3X seed is also the only collateral candidate.
	in := registerInput{newInput: newInput{
		buildInput: buildInput{ChangeAddress: fixtureWallet}, profileInput: profileInput{Name: new("Agent")},
		Controller: fixtureRoot().Controller, Parties: []partyInput{{partyRefInput: partyRefInput{"Accountable", "controller"}}},
	}}
	r, err := b.buildRegister(in)
	if err != nil {
		t.Fatal(err)
	}
	tx := builtTx(t, r.tx)
	isSeed := func(input common.TransactionInput) bool {
		return input.Id().String() == fixtureSeed && input.Index() == 0
	}
	if !slices.ContainsFunc(tx.Inputs(), isSeed) || !slices.ContainsFunc(tx.Collateral(), isSeed) {
		t.Fatalf("expected the seed to fund the transaction on success and cover collateral on failure: %v, %v", tx.Inputs(), tx.Collateral())
	}
}

func TestActorAcceptsEscapedController(t *testing.T) {
	actor, err := actorFrom(json.RawMessage(`"\u0063ontroller"`))
	if err != nil || actor.party {
		t.Fatalf("Escaped controller actor = %+v, %v", actor, err)
	}
}

func TestIdentityRecordLifecycleTransactions(t *testing.T) {
	b, f := fixtureBuilder(t)
	id, successor := fixtureIDs[0], fixtureIDs[1]
	partyHash := strings.Repeat("07", 28)
	record, replacement := fixtureRoot(), fixtureRoot()
	record.Parties = append(record.Parties, identity.Party{Role: "Accountable", Signer: identity.Signer{Type: "KeyHash", Hash: partyHash}, NotBefore: record.CreatedAt, Rights: 3})
	replacement.Controller = strings.Repeat("08", 32)
	row := len(f.outputs)
	f.outputs = append(f.outputs, fixtureRecord(t, b.deployment, id, record, 0), fixtureRecord(t, b.deployment, successor, replacement, 1))
	in := recordInput{buildInput{ChangeAddress: fixtureWallet}, did(id)}
	apply := func(result spendResult, err error) identity.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		tx := builtTx(t, result.tx)
		out := tx.Outputs()[result.index]
		actual, err := identity.Decode(out.Datum().Cbor())
		if err != nil {
			t.Fatal(err)
		}
		next := fixtureRecord(t, b.deployment, id, actual, 0)
		next.Value = tokenValue(out.Amount().Int64(), b.deployment.IdentityHash, id)
		f.outputs[row] = next
		return actual
	}
	// The Controller and a notice protect the party. The party need not sign the notice.
	updated, err := b.buildUpdate(updateInput{recordInput: in, profileInput: profileInput{Name: new("Updated Agent")},
		AnnounceRemoval: []noticeInput{{partyRefInput: partyRefInput{"Accountable", partyHash}}}, Deposit: new(12.345678),
	})
	actual := apply(updated, err)
	if actual.Name != textHex("Updated Agent") || actual.Parties[1].RemovalAfter == nil || *actual.Parties[1].RemovalAfter != b.window.hi+weekMS || updated.lovelace != 12_345_678 || len(builtTx(t, updated.tx).RequiredSigners()) != 1 {
		t.Fatalf("wrong notice, deposit, or signer: %+v, %d", actual, updated.lovelace)
	}
	// A notice does not remove the party's authority before the party leaves.
	suspended, err := b.buildSuspend(suspendInput{recordInput: in, Actor: json.RawMessage(`{"party_index":1.0}`), Reason: json.RawMessage(`"securityInvestigation"`), Days: new(whole(3))})
	actual = apply(suspended, err)
	if actual.Status.Type != "Suspended" || actual.Status.Holds[0].By.Hash != partyHash || actual.Status.Holds[0].Until != b.window.lo+3*dayMS || suspended.signers[0].KeyHash != partyHash {
		t.Fatalf("wrong hold: %+v, %+v", actual.Status, suspended.signers)
	}
	if actual := apply(b.buildUnsuspend(unsuspendInput{recordInput: in, Author: &partyHash})); actual.Status.Type != "Active" {
		t.Fatalf("the author's last hold must lift: %+v", actual.Status)
	}
	rotated := strings.Repeat("09", 32)
	changed, err := b.buildSpend(in, func(current identity.Entry, _ validity) (spendPlan, error) { return changeController(current, rotated) })
	actual = apply(changed, err)
	if actual.Controller != rotated || actual.SubagentEpoch != 1 || len(builtTx(t, changed.tx).RequiredSigners()) != 2 {
		t.Fatalf("wrong controller rotation: %+v", actual)
	}
	live := apply(b.buildSpend(in, endSubagents))
	if live.SubagentEpoch != 2 {
		t.Fatalf("end subagents must raise the epoch: %+v", live)
	}
	actor := json.RawMessage(`{"role":"Accountable","signer":"` + partyHash + `"}`)
	revoked, err := b.buildRevoke(revokeInput{recordInput: in, Actor: actor, Reason: json.RawMessage(`"keyCompromise"`), InvalidFrom: new(whole(live.CreatedAt))})
	actual = apply(revoked, err)
	if actual.Status.Type != "Revoked" || actual.Status.By.Hash != partyHash || actual.Status.InvalidFrom == nil || *actual.Status.InvalidFrom != live.CreatedAt || len(actual.Parties) > 0 || actual.Endpoint != "" || revoked.lovelace != updated.lovelace {
		t.Fatalf("wrong revocation tombstone: %+v", actual)
	}
	withSuccessor, err := b.buildSetSuccessor(successorInput{in, successor})
	actual = apply(withSuccessor, err)
	if actual.Status.Successor != successor || len(builtTx(t, withSuccessor.tx).RequiredSigners()) != 2 {
		t.Fatalf("wrong successor or signer: %+v", actual.Status)
	}
	reclaimed, err := b.buildSpend(in, reclaim)
	actual = apply(reclaimed, err)
	if reclaimed.returned <= 0 || reclaimed.returned+reclaimed.lovelace != updated.lovelace || actual.Status.Successor != successor {
		t.Fatalf("reclaim must return only the excess and keep the tombstone: %+v", reclaimed)
	}
	if _, err := b.buildSpend(in, reclaim); err == nil || !strings.Contains(err.Error(), "so there is nothing to reclaim.") {
		t.Fatalf("a tombstone at the ledger minimum cannot be reclaimed again: %v", err)
	}
	f.outputs[row] = fixtureRecord(t, b.deployment, id, live, 0)
	retired, err := b.buildRetire(retireInput{recordInput: in, Successor: &successor, TakeDeposit: true})
	actual = apply(retired, err)
	if actual.Status.Type != "Retired" || actual.Status.Successor != successor || retired.returned+retired.lovelace != minRecord || retired.returned <= 0 {
		t.Fatalf("retire and reclaim in one build must leave a minimal tombstone: %+v", retired)
	}
}
