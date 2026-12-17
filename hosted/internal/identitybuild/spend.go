package identitybuild

import (
	"errors"
	"fmt"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	dp "github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

// The numbers are the IdentitySpend constructor indices, not the tool order.
type action uint

const (
	updateAction action = iota
	changeControllerAction
	suspendAction
	unsuspendAction
	revokeAction
	retireAction
	reclaimAction
	setSuccessorAction
	bumpEpochAction
	recoverInitAction
	recoverCancelAction
	recoverFinalizeAction
)

var actionNames = [...]string{
	"Update", "ChangeController", "Suspend", "Unsuspend", "Revoke", "Retire",
	"Reclaim", "SetSuccessor", "BumpEpoch", "RecoverInit", "RecoverCancel", "RecoverFinalize",
}

func (a action) String() string { return actionNames[a] }

func (a action) data(field dp.PlutusData) dp.PlutusData {
	if field == nil {
		return p.Constr(uint(a))
	}
	return p.Constr(uint(a), field)
}

type droppedHold struct {
	hold identity.Hold
	why  string
}

type spendPlan struct {
	action  action
	field   dp.PlutusData
	next    identity.Record
	signers ledger.Signers
	refs    []common.Utxo
	appoint bool
	summary string
	deposit *int64
	minOnly bool

	// Facts shown for an action, apart from the record and signer list.
	changes   []string
	notes     []string
	kept      []identity.Hold
	dropped   []droppedHold
	author    identity.Signer
	guardians []int
}

type spendResult struct {
	tx ledger.Build
	spendPlan
	id       string
	index    int
	lovelace int64
	returned int64
}

func (b *builder) buildSpend(input recordInput, plan func(identity.Entry, validity) (spendPlan, error)) (spendResult, error) {
	id, err := ledger.Identifier(input.DID)
	if err != nil {
		return spendResult{}, err
	}
	if err := b.open(input.buildInput); err != nil {
		return spendResult{}, err
	}
	current, err := identity.Require(b.ctx, b.node, b.deployment, id, "record")
	if err != nil {
		return spendResult{}, err
	}
	needsConfig := containsModule1(current.Record.Parties)
	if needsConfig {
		if err := b.requireConfig(); err != nil {
			return spendResult{}, err
		}
	}
	decided, err := plan(current, b.window)
	if err != nil {
		return spendResult{}, err
	}
	needsConfig = needsConfig || containsModule1(decided.next.Parties)
	if needsConfig {
		if err := b.requireConfig(); err != nil {
			return spendResult{}, err
		}
	}
	if err := refuseInvalid(decided.next, b.m1); err != nil {
		return spendResult{}, err
	}
	coin := current.UTxO.Output.Amount()
	if !coin.IsInt64() {
		return spendResult{}, errors.New("The record holds an AP3X amount outside the range of the builder.")
	}
	was := coin.Int64()
	requested := was
	if decided.minOnly {
		requested = 0
	} else if decided.deposit != nil {
		requested = *decided.deposit
	}
	if !identity.Terminal(decided.next.Status) && requested < minRecord {
		return spendResult{}, errors.New("A live record keeps at least 10 AP3X.")
	}
	payment, err := b.recordPayment(decided.next, id, requested)
	if err != nil {
		return spendResult{}, err
	}
	if decided.action == reclaimAction && was <= payment.Lovelace {
		return spendResult{}, fmt.Errorf("The tombstone of %s holds %s AP3X, not more than its ledger minimum of %s AP3X, so there is nothing to reclaim.", did(id), render.Units(was), render.Units(payment.Lovelace))
	}
	ref, err := b.identityReference()
	if err != nil {
		return spendResult{}, err
	}
	refInputs := append([]common.Utxo{ref}, decided.refs...)
	tx, err := b.transaction(refInputs, needsConfig, decided.appoint)
	if err != nil {
		return spendResult{}, err
	}
	redeemer, err := datumOf(decided.action.data(decided.field))
	if err != nil {
		return spendResult{}, err
	}
	tx.Spend(current.UTxO, redeemer)
	tx.AddPayment(payment)
	built, outputs, err := b.finish(tx, &decided.signers)
	if err != nil {
		return spendResult{}, err
	}
	index, now, err := recordOutput(outputs, payment)
	return spendResult{built, decided, id, index, now, was - now}, err
}

func requireLive(entry identity.Entry) error {
	if identity.Terminal(entry.Record.Status) {
		return fmt.Errorf("%s has ended (%s); only Reclaim and SetSuccessor apply to it.", did(entry.ID), entry.Record.Status.Type)
	}
	return nil
}

func controllerSigns(record identity.Record) ledger.Signers {
	var signers ledger.Signers
	addKey(&signers, record.Controller, "controller")
	return signers
}

func plural[T ~int | ~int64](n T, single, multiple string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", single)
	}
	return fmt.Sprintf("%d %s", n, multiple)
}
