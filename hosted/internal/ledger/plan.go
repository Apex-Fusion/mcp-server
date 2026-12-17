package ledger

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// Tx keeps script actions separate until balance time. Apollo's automatic
// evaluation needs a signature from each required signer on a temporary body.
// The hosted service has no keys. Instead, supply explicit budgets to Apollo
// and measure the resulting body with the real required signer hashes intact.
type Tx struct {
	*apollo.Apollo
	chain       *Chain
	spends      []spend
	mints       []mint
	withdrawals []withdrawal
	err         error
}
type action struct {
	redeemer common.Datum
	budget   common.ExUnits
}
type spend struct {
	action
	input common.Utxo
}
type mint struct {
	action
	units []apollo.Unit
}
type withdrawal struct {
	action
	address common.Address
	amount  uint64
}

// AddSeed forces the identifier's seed (or a required fee input) to be spent.
// Apollo excludes preselected inputs from automatic collateral selection.
// The ledger permits overlap when this is the only eligible pure output:
// spending succeeds or collateral is taken, never both.
func (p *Tx) AddSeed(seed common.Utxo) {
	p.AddInput(seed)
	if seed.Output.Assets() != nil || seed.Output.Amount().Uint64() < 5_000_000 {
		return
	}
	for _, u := range p.chain.Wallet {
		if evaluationKey(u.Id) != evaluationKey(seed.Id) && u.Output.Assets() == nil && u.Output.Amount().Uint64() >= 5_000_000 {
			return
		}
	}
	p.AddCollateral(seed)
}

func (p *Tx) Spend(u common.Utxo, r common.Datum) {
	p.spends = append(p.spends, spend{action: action{redeemer: r}, input: u})
}
func (p *Tx) Issue(u apollo.Unit, r common.Datum) {
	u.PolicyId = strings.ToLower(u.PolicyId)
	// A minting policy runs once, even if it creates several token names.
	for i := range p.mints {
		m := &p.mints[i]
		if m.units[0].PolicyId != u.PolicyId {
			continue
		}
		if !m.redeemer.Data.Equal(r.Data) {
			p.err = errors.New("conflicting redeemers for one minting policy")
			return
		}
		m.units = append(m.units, u)
		return
	}
	p.mints = append(p.mints, mint{action: action{redeemer: r}, units: []apollo.Unit{u}})
}
func (p *Tx) Withdraw(addr common.Address, n uint64, r common.Datum) {
	p.withdrawals = append(p.withdrawals, withdrawal{action: action{redeemer: r}, address: addr, amount: n})
}

func (p *Tx) build() *apollo.Apollo {
	a := p.Clone()
	for _, s := range p.spends {
		a.CollectFrom(s.input, s.redeemer, s.budget)
	}
	for _, m := range p.mints {
		a.Mint(m.units[0], &m.redeemer, &m.budget)
		for _, u := range m.units[1:] {
			a.Mint(u, nil, nil)
		}
	}
	for _, w := range p.withdrawals {
		a.AddWithdrawal(w.address, w.amount, &w.redeemer, &w.budget)
	}
	return a
}
func (p *Tx) complete(floor int64) (*apollo.Apollo, error) {
	if p.err != nil {
		return nil, p.err
	}
	if len(p.spends)+len(p.mints)+len(p.withdrawals) == 0 && floor == 0 {
		return p.Complete()
	}
	// SetFee disables size and reference fee estimation. Calculate the fee
	// first, then enforce the family floor only when the estimate was lower.
	tx, err := p.build().Complete()
	if err != nil {
		return nil, err
	}
	if tx.GetTx().Fee().Int64() < floor {
		return p.build().SetFee(floor).Complete()
	}
	return tx, nil
}

func (p *Tx) measure(built *apollo.Apollo, wire []byte) (bool, error) {
	tx := built.GetTx()
	inputs := tx.Inputs()
	resolved := make([]common.Utxo, 0, len(inputs))
	bindings := make(map[common.RedeemerKey]*action)
	// An extra funding input can renumber spending redeemers. Bind each new
	// estimate by output reference, never by the previous transaction's index.
	for i, in := range inputs {
		key := evaluationKey(in)
		if j := slices.IndexFunc(p.spends, func(s spend) bool { return evaluationKey(s.input.Id) == key }); j >= 0 {
			bindings[common.RedeemerKey{Tag: common.RedeemerTagSpend, Index: uint32(i)}] = &p.spends[j].action
			resolved = append(resolved, p.spends[j].input)
		} else if j := slices.IndexFunc(p.chain.Wallet, func(u common.Utxo) bool { return evaluationKey(u.Id) == key }); j >= 0 {
			resolved = append(resolved, p.chain.Wallet[j])
		}
	}
	slices.SortFunc(p.mints, func(a, b mint) int { return strings.Compare(a.units[0].PolicyId, b.units[0].PolicyId) })
	for i := range p.mints {
		bindings[common.RedeemerKey{Tag: common.RedeemerTagMint, Index: uint32(i)}] = &p.mints[i].action
	}
	slices.SortFunc(p.withdrawals, func(a, b withdrawal) int {
		return strings.Compare(a.address.StakeKeyHash().String(), b.address.StakeKeyHash().String())
	})
	for i := range p.withdrawals {
		bindings[common.RedeemerKey{Tag: common.RedeemerTagReward, Index: uint32(i)}] = &p.withdrawals[i].action
	}
	used, err := p.chain.EvaluateTx(wire, resolved)
	if err != nil {
		return false, err
	}
	ws := &tx.WitnessSet.WsRedeemers
	if len(used) != ws.Len() || len(bindings) != ws.Len() {
		return false, errors.New("execution budget count does not match the transaction")
	}
	mem, err := evaluationLimit("max_tx_ex_mem", p.chain.Params.MaxTxExMem)
	if err != nil {
		return false, err
	}
	steps, err := evaluationLimit("max_tx_ex_steps", p.chain.Params.MaxTxExSteps)
	if err != nil {
		return false, err
	}
	done := true
	for key, r := range ws.Iter() {
		actual, ok := used[key]
		a := bindings[key]
		if !ok || a == nil || actual.Memory < 0 || actual.Steps < 0 {
			return false, fmt.Errorf("invalid or missing execution budget for %v", key)
		}
		a.budget.Memory = max(r.ExUnits.Memory, actual.Memory)
		a.budget.Steps = max(r.ExUnits.Steps, actual.Steps)
		if a.budget != r.ExUnits {
			done = false
		}
		if a.budget.Memory > mem || a.budget.Steps > steps {
			return false, errors.New("declared execution units exceed the transaction limit")
		}
		mem -= a.budget.Memory
		steps -= a.budget.Steps
	}
	return done, nil
}
