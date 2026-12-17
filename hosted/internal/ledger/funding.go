package ledger

import (
	"context"
	"errors"
	"slices"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const collateralAmount = 5_000_000

// UsableCollateral reports whether this pure key output can take exactly the
// collateral amount and either omit the return or make a legal return output.
func UsableCollateral(c *Chain, u common.Utxo) bool {
	if u.Output == nil || u.Output.Assets() != nil {
		return false
	}
	addr := u.Output.Address()
	if addr.Type() != common.AddressTypeKeyKey && addr.Type() != common.AddressTypeKeyNone {
		return false
	}
	amount := u.Output.Amount()
	if amount == nil || !amount.IsInt64() || amount.Int64() < collateralAmount {
		return false
	}
	left := amount.Int64() - collateralAmount
	if left == 0 {
		return true
	}
	out := apollo.NewBabbageOutput(c.Address, apollo.NewSimpleValue(uint64(left)), nil, nil)
	minimum, err := apollo.MinLovelacePostAlonzo(&out, c.Params.CoinsPerUtxoByteValue())
	return err == nil && left >= minimum
}

// ReserveCollateral leaves the smallest usable output unspent if the other
// inputs can cover the lock, fees and change of step one.
func (c *Chain) ReserveCollateral(need uint64) []common.Utxo {
	best := -1
	var smallest uint64
	for i, u := range c.Wallet {
		n := u.Output.Amount().Uint64()
		if (best < 0 || n < smallest) && UsableCollateral(c, u) {
			best, smallest = i, n
			if n == collateralAmount {
				break
			}
		}
	}
	if best < 0 {
		return nil
	}
	for i, u := range c.Wallet {
		if i == best {
			continue
		}
		n := u.Output.Amount().Uint64()
		if n >= need {
			return slices.Concat(c.Wallet[:best], c.Wallet[best+1:])
		}
		need -= n
	}
	return nil
}

// HasCollateralAfter checks the wallet as it will be after a successful
// first step, including its change but not the inputs that were spent.
func (c *Chain) HasCollateralAfter(b Build) bool {
	for i := range b.Outputs {
		out := &b.Outputs[i]
		if out.Address().String() == c.Address.String() && UsableCollateral(c, common.Utxo{Output: out}) {
			return true
		}
	}
	spent := make(map[evaluationInputKey]bool, len(b.Inputs))
	for _, in := range b.Inputs {
		spent[evaluationKey(in)] = true
	}
	for _, u := range c.Wallet {
		if !spent[evaluationKey(u.Id)] && UsableCollateral(c, u) {
			return true
		}
	}
	return false
}

func hasUTxO(utxos []common.Utxo, key evaluationInputKey) bool {
	return slices.ContainsFunc(utxos, func(u common.Utxo) bool { return evaluationKey(u.Id) == key })
}

func (p *Tx) chooseCollateral() *common.Utxo {
	var pinned, separate *common.Utxo
	for i, u := range p.chain.Wallet {
		// An exact collateral input needs no collateral-return output. It
		// also leaves the large wallet outputs free to fund payments.
		exact := u.Output.Amount().Uint64() == collateralAmount
		if separate != nil && !exact {
			continue
		}
		key := evaluationKey(u.Id)
		if hasUTxO(p.chain.Refs, key) || !UsableCollateral(p.chain, u) {
			continue
		}
		if !hasUTxO(p.inputs, key) {
			separate = &p.chain.Wallet[i]
			if exact {
				return separate
			}
		} else if pinned == nil || exact {
			pinned = &p.chain.Wallet[i]
		}
	}
	if separate != nil {
		return separate
	}
	return pinned
}

// Keep Apollo's selector and observe its final selection. Its pinned-input
// path can fund min-UTxO change; its ordinary selection path may stop at the
// payment plus fee without reserving the coin that change needs.
type fundingSelection struct {
	apollo.CoinSelector
	selected  []common.Utxo
	available []common.Utxo
	err       error
}

func (s *fundingSelection) Select(ctx context.Context, available []common.Utxo, target apollo.Value) ([]common.Utxo, error) {
	s.selected, s.err = s.CoinSelector.Select(ctx, available, target)
	s.available = available
	return s.selected, s.err
}

// The fee used for selection does not include the change output. If the
// final fee leaves too little change, pin an additional input as well.
func (s *fundingSelection) topUp() *common.Utxo {
	used := make(map[evaluationInputKey]bool, len(s.selected))
	for _, u := range s.selected {
		used[evaluationKey(u.Id)] = true
	}
	var best *common.Utxo
	for i, u := range s.available {
		if used[evaluationKey(u.Id)] {
			continue
		}
		if best == nil || (u.Output.Assets() == nil && best.Output.Assets() != nil) ||
			(u.Output.Assets() == nil) == (best.Output.Assets() == nil) && u.Output.Amount().Cmp(best.Output.Amount()) > 0 {
			best = &s.available[i]
		}
	}
	return best
}

func (p *Tx) hasAssetInput(selected []common.Utxo) bool {
	hasAssets := func(u common.Utxo) bool { return u.Output.Assets() != nil }
	return len(p.mints) != 0 || slices.ContainsFunc(selected, hasAssets) || slices.ContainsFunc(p.inputs, hasAssets) ||
		slices.ContainsFunc(p.spends, func(s spend) bool { return hasAssets(s.input) })
}

var errChangeFunding = errors.New("insufficient funds to make a valid change output")

func (p *Tx) complete(floor int64) (*apollo.Apollo, error) {
	if p.err != nil {
		return nil, p.err
	}
	collateral := p.collateral
	var automatic *common.Utxo
	if len(collateral) == 0 && len(p.spends)+len(p.mints)+len(p.withdrawals) != 0 {
		automatic = p.chooseCollateral()
		if automatic == nil {
			return nil, errors.New("no usable pure AP3X collateral output; supply exactly 5 AP3X or enough for the collateral return")
		}
		collateral = []common.Utxo{*automatic}
	}

	var pinned []common.Utxo
	var overlap *common.Utxo
	if len(p.inputs)+len(p.spends) == 0 && len(p.chain.Wallet) == 1 {
		u := &p.chain.Wallet[0]
		if hasUTxO(collateral, evaluationKey(u.Id)) {
			// This is also the only way to make the regular input set nonempty.
			overlap = u
		}
	}
	var selector apollo.CoinSelector = apollo.NewMACSSelector()
	if p.sponsored {
		// Like Lucid, take the largest funding inputs first. Without input
		// resolution the other signers count the wallet's change as outflow.
		selector = &apollo.LargestFirstSelector{}
	}
	var fixedFee, padding int64
	for {
		a := p.build()
		if automatic != nil {
			a.AddCollateral(*automatic)
		}
		for _, u := range pinned {
			a.AddInput(u)
		}
		if overlap != nil {
			a.AddInput(*overlap)
		}
		if fixedFee != 0 {
			a.ForceFee(fixedFee - padding).SetFeePadding(padding)
		}
		selected := fundingSelection{CoinSelector: selector}
		built, err := a.SetCoinSelector(&selected).Complete()
		shortChange := false
		if err == nil {
			body := &built.GetTx().Body
			index := p.changeIndex(built)
			if floor > 0 && body.TxFee < uint64(floor) {
				fixedFee = floor
				padding = floor - int64(body.TxFee)
				if index >= 0 {
					// Apollo's selection quote excludes the change output.
					n, err := apollo.OutputCborSize(&body.TxOutputs[index])
					if err != nil {
						return nil, err
					}
					padding += int64(n) * p.chain.Params.MinFeeCoefficient
				}
				padding = min(fixedFee, padding)
				continue
			}
			if index >= 0 {
				return built, nil
			}
			if len(body.TxOutputs) != 0 {
				minimum, err := p.minFee(built, floor)
				if err != nil {
					return nil, err
				}
				if body.TxFee == uint64(minimum) {
					return built, nil
				}
			}
			err, shortChange = errChangeFunding, true
		} else if a.GetTx() == nil && len(selected.selected) != 0 && p.hasAssetInput(selected.selected) {
			// The selected tokens can leave too little AP3X for change.
			shortChange = true
		}

		if shortChange && len(pinned) == 0 && len(selected.selected) != 0 && len(selected.selected) < len(selected.available) {
			if extra := selected.topUp(); extra != nil {
				pinned = append(selected.selected, *extra)
				continue
			}
		}
		selectionShort := selected.err != nil && !errors.Is(selected.err, context.Canceled) && !errors.Is(selected.err, context.DeadlineExceeded)
		if overlap == nil && (shortChange || selectionShort) {
			// Regular and collateral inputs are consumed on different paths.
			// Only spend the reserved input if separate funding did not work.
			for i, u := range collateral {
				key := evaluationKey(u.Id)
				if !hasUTxO(p.inputs, key) && hasUTxO(p.chain.Wallet, key) {
					overlap = &collateral[i]
					break
				}
			}
			if overlap != nil {
				continue
			}
		}
		return nil, err
	}
}
