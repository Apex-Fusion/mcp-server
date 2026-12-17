package reputation

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

func (b *builder) open(a buildRequest) (string, error) {
	record := b.records[0].Record
	if err := assertActive(b.records, b.window); err != nil {
		return "", err
	}
	caps, err := stakedCapabilities(a.Capabilities, record.Capabilities, b.did)
	if err != nil {
		return "", err
	}
	owner := b.wallet
	if a.Owner != nil {
		owner = strings.ToLower(*a.Owner)
	}
	if err := assertDeclaredOwner(record, owner, b.did); err != nil {
		return "", err
	}
	datum := stakeDatum{agent: b.id, owner: owner, stakeID: seedStakeID, amount: openingAmount, updated: b.lo + 60_000, capabilities: caps}
	payment, err := stakePayment(datum, openingAmount, nil)
	if err != nil {
		return "", err
	}
	if err := payment.EnsureMinUTXO(b.chain); err != nil {
		return "", err
	}
	held, err := agentOutputs(b.ctx, b.chain.Node, b.id, true)
	if err != nil {
		return "", err
	}
	if err := assertNoStake(held, b.did, record); err != nil {
		return "", err
	}
	if len(held.openings) != 0 && !a.AllowSecondOpening {
		return "", fmt.Errorf("An opening output that names %s is already at the reputation address. Step 2 (vector_build_reputation_stake) can spend any of them with any owner key that the record declares: pass one as opening_ref, and owner_key_hash when you want another owner than the one it names. When step 2 cannot use any of them, pass allow_second_opening true to build a new opening output; each opening output locks its AP3X until a CreateStake spends it. Listed (at most %d, the ones whose owner the record declares first): %s. Nothing was built.", b.did, maxListedOpenings, openingList(held.openings, record))
	}
	amount := b.refs.minimum
	if a.Amount != nil {
		amount = b.amount
	}
	if amount < b.refs.minimum {
		return "", fmt.Errorf("The stake must be at least %s, the module's min_self_stake; %s is less.", ada(b.refs.minimum), ada(amount))
	}
	if err := assertMeansForStake(b.chain, payment.Lovelace, amount); err != nil {
		return "", err
	}
	var built builtOutput
	var kept bool
	plan := transactionPlan{payment: payment}
	if rest := b.chain.ReserveCollateral(uint64(payment.Lovelace) + twoStepFeeAllowance); rest != nil {
		chain := *b.chain
		chain.Wallet = rest
		built, err = b.assemble(&chain, plan, nil)
		kept = err == nil
	}
	if !kept {
		built, err = b.assemble(b.chain, plan, nil)
		if err != nil {
			return "", err
		}
		if !b.chain.HasCollateralAfter(built.Build) {
			return "", errors.New("Collateral required: the opening would leave no usable pure AP3X output for step 2. Keep a separate 5 AP3X output. Nothing was built.")
		}
	}
	others, more := shownOpenings(held.openings, record)
	return b.openText(built, datum, amount, kept, outputRefs(others), more)
}

func (b *builder) create(a buildRequest) (string, error) {
	record := b.records[0].Record
	held, err := agentOutputs(b.ctx, b.chain.Node, b.id, true)
	if err != nil {
		return "", err
	}
	if err := assertNoStake(held, b.did, record); err != nil {
		return "", err
	}
	opening, err := readOpening(b.ctx, b.chain.Node, a.OpeningRef)
	if err != nil {
		return "", err
	}
	if err := assertActive(b.records, b.window); err != nil {
		return "", err
	}
	caps, err := stakedCapabilities(a.Capabilities, record.Capabilities, b.did)
	if err != nil {
		return "", err
	}
	if opening.datum.agent != b.id {
		return "", fmt.Errorf("The opening output %s names another agent (did:vector:%s), not %s; make one for this agent with vector_build_reputation_stake_open.", opening.ref, opening.datum.agent, b.did)
	}
	owner := opening.datum.owner
	if a.Owner != nil {
		owner = strings.ToLower(*a.Owner)
		if err := assertDeclaredOwner(record, owner, b.did); err != nil {
			return "", err
		}
	} else if !isDeclared(record, owner) {
		return "", fmt.Errorf("The opening output %s names the owner key %s, and the record of %s does not declare that key now. Pass owner_key_hash with the controller key or with a key that the record lists with the transaction purpose. Nothing was built.", opening.ref, owner, b.did)
	}
	amount := b.refs.minimum
	if a.Amount != nil {
		amount = b.amount
	}
	if amount < b.refs.minimum {
		return "", fmt.Errorf("The stake must be at least %s, the module's min_self_stake (validate_create_stake rule 4); %s is less.", ada(b.refs.minimum), ada(amount))
	}
	ready, err := readyAt(b.hi, b.refs.stakeParams)
	if err != nil {
		return "", err
	}
	controller := identity.KeyHash(record.Controller)
	signers := stakeSigners(controller, b.did, owner)
	datum := stakeDatum{agent: b.id, owner: owner, stakeID: opening.ref, amount: amount, updated: b.hi, capabilities: caps}
	token := tokenName(b.id)
	payment, err := stakePayment(datum, amount, token)
	if err != nil {
		return "", err
	}
	built, err := b.assemble(b.chain, transactionPlan{payment: payment, input: &opening, redeemer: p.Constr(0), mint: true, signers: signers}, token)
	if err != nil {
		return "", err
	}
	return b.createText(built, datum, opening, controller, payment.Units[0].PolicyId+payment.Units[0].Name, ready, signers)
}

type ownerAction uint8

const (
	increase           ownerAction = 1
	decrease           ownerAction = 2
	updateCapabilities ownerAction = 3
)

type continuation struct {
	datum              stakeDatum
	lovelace           int64
	redeemer           p.Data
	payout             *apollo.Payment
	payee, payeeReason string
}

func (b *builder) change(a buildRequest, action ownerAction) (string, error) {
	held, err := agentOutputs(b.ctx, b.chain.Node, b.id, false)
	if err != nil {
		return "", err
	}
	old, err := pickStake(held.stakes, b.did, a.StakeRef)
	if err != nil {
		return "", err
	}
	if action != increase {
		b.window, err = cooldownWindow(b.now, b.window, old.datum, b.refs.stakeParams)
		if err != nil {
			return "", err
		}
	}
	plan, err := b.planChange(a, old, action)
	if err != nil {
		return "", err
	}
	ready, err := readyAt(plan.datum.updated, b.refs.stakeParams)
	if err != nil {
		return "", err
	}
	controller := identity.KeyHash(b.records[0].Record.Controller)
	owner := plan.datum.owner
	if action == decrease {
		owner = ""
	}
	signers := stakeSigners(controller, b.did, owner)
	token := tokenName(b.id)
	payment, err := stakePayment(plan.datum, plan.lovelace, token)
	if err != nil {
		return "", err
	}
	built, err := b.assemble(b.chain, transactionPlan{payment: payment, payout: plan.payout, input: &old, redeemer: plan.redeemer, signers: signers}, token)
	if err != nil {
		return "", err
	}
	return b.changeText(action, built, old, plan, controller, ready, signers)
}

func (b *builder) planChange(a buildRequest, old stakeOutput, action ownerAction) (continuation, error) {
	record := b.records[0].Record
	held := old.utxo.Output.Amount()
	if !held.IsInt64() {
		return continuation{}, errors.New("The stake output's AP3X is out of range; nothing was built.")
	}
	plan := continuation{datum: old.datum, lovelace: held.Int64()}
	plan.datum.updated = b.hi
	switch action {
	case increase:
		if b.amount <= 0 {
			return plan, errors.New("The amount to add must be more than 0.")
		}
		if err := assertActive(b.records, b.window); err != nil {
			return plan, err
		}
		if missing := missingCapabilities(old.datum.capabilities, record.Capabilities); len(missing) != 0 {
			return plan, fmt.Errorf("The record of %s no longer lists %s, which the stake backs. IncreaseStake needs a record that lists each staked capability (validate_increase_stake rule 4): change the staked capabilities first with vector_build_reputation_stake_update_capabilities.", b.did, capabilityList(missing))
		}
		if max(plan.datum.amount, plan.lovelace) > math.MaxInt64-b.amount {
			return plan, errors.New("The new stake amount is out of range; nothing was built.")
		}
		plan.datum.amount += b.amount
		plan.lovelace = max(plan.lovelace+b.amount, plan.datum.amount)
		plan.redeemer = p.Constr(uint(increase))
	case updateCapabilities:
		caps, err := stakedCapabilities(a.Capabilities, record.Capabilities, b.did)
		if err != nil {
			return plan, err
		}
		if err := assertActive(b.records, b.window); err != nil {
			return plan, err
		}
		if locks := len(old.datum.locks); locks > 0 {
			return plan, fmt.Errorf("%d open challenge(s) lock the stake %s: its capabilities cannot change until they close (validate_update_capabilities rule 4). Nothing was built.", locks, old.ref)
		}
		plan.datum.capabilities = caps
		plan.redeemer = p.Constr(uint(updateCapabilities), listData(caps))
	case decrease:
		if b.amount <= 0 {
			return plan, errors.New("The amount to take out must be more than 0.")
		}
		if old.datum.amount < math.MinInt64+b.amount {
			return plan, errors.New("The stake amount is out of range; nothing was built.")
		}
		remaining := old.datum.amount - b.amount
		if remaining < b.refs.minimum {
			var most int64
			if old.datum.amount > b.refs.minimum {
				most = old.datum.amount - b.refs.minimum
			}
			return plan, fmt.Errorf("The stake counts %s; taking out %s would leave %s, below the module minimum of %s (min_self_stake), which the owner cannot withdraw. The most that can be taken out is %s.", ada(old.datum.amount), ada(b.amount), ada(remaining), ada(b.refs.minimum), ada(most))
		}
		if locks := len(old.datum.locks); locks > 0 {
			return plan, fmt.Errorf("%d open challenge(s) lock the stake %s: it cannot decrease until they close (validate_decrease_stake rule 4). Nothing was built.", locks, old.ref)
		}
		if plan.lovelace < b.amount {
			return plan, errors.New("The stake output holds less AP3X than the requested payout; nothing was built.")
		}
		plan.payee, plan.payeeReason = payeeOf(record, plan.datum.owner)
		address := b.chain.Address
		if plan.payee != b.wallet {
			hash, err := hex.DecodeString(plan.payee)
			if err != nil {
				return plan, err
			}
			address, err = common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, hash, nil)
			if err != nil {
				return plan, err
			}
		}
		payout := &apollo.Payment{Receiver: address}
		if err := payout.EnsureMinUTXO(b.chain); err != nil {
			return plan, err
		}
		if b.amount < payout.Lovelace {
			return plan, fmt.Errorf("The payout of %s is below the ledger minimum of an output, %s; take out at least that much.", ada(b.amount), ada(payout.Lovelace))
		}
		payout.Lovelace = b.amount
		plan.payout = payout
		plan.datum.amount = remaining
		plan.lovelace -= b.amount
		plan.redeemer = p.Constr(uint(decrease), p.Int(b.amount))
	}
	return plan, nil
}
