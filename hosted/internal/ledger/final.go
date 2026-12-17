package ledger

import (
	"errors"
	"fmt"
	"math"

	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

// The signer adds field 0, tag 258 and an array of [32-byte key, 64-byte
// signature]. The witness map always has fewer than 24 fields. Only the array
// header can grow. All funding and collateral at this builder use one wallet.
func signingBytes(tx *conway.ConwayTransaction, wallet common.Blake2b224) int {
	keys := map[common.Blake2b224]struct{}{wallet: {}}
	for _, hash := range tx.RequiredSigners() {
		keys[hash] = struct{}{}
	}
	n := len(keys)
	size := 1 + 3 + 1 + 101*n
	if n >= 24 {
		size++
	}
	if n >= 256 {
		size++
	}
	return size
}

// Resolve only the selected outputs. A script attached to an input contributes
// to the fee, but only a script required by a purpose contributes a language
// view to the integrity hash. Those are different sets in Conway.
func (p *Tx) inputCosts(tx *conway.ConwayTransaction) (int64, error) {
	inputs := tx.Body.TxInputs.Items()
	state := evaluationState{utxos: make(map[evaluationInputKey]common.Utxo, len(inputs)+len(p.chain.Refs))}
	for _, in := range inputs {
		state.utxos[evaluationKey(in)] = common.Utxo{}
	}
	for _, s := range p.spends {
		state.utxos[evaluationKey(s.input.Id)] = s.input
	}
	for _, u := range p.inputs {
		state.utxos[evaluationKey(u.Id)] = u
	}
	for _, u := range p.chain.Wallet {
		key := evaluationKey(u.Id)
		if _, selected := state.utxos[key]; selected {
			state.utxos[key] = u
		}
	}
	for _, u := range p.chain.Refs {
		state.utxos[evaluationKey(u.Id)] = u
	}
	refBytes := 0
	for _, u := range state.utxos {
		if u.Output == nil {
			return 0, errors.New("cannot price an unresolved transaction input")
		}
		if provider.UnverifiedScriptBytes(u) {
			return 0, fmt.Errorf("the exact reference script bytes of %s are unavailable; cannot calculate the fee", Ref(u))
		}
		if script := u.Output.ScriptRef(); script != nil {
			refBytes += len(script.RawScriptBytes())
		}
	}
	pp := &p.chain.Params
	var cost int64
	if refBytes != 0 {
		cost = backend.TierRefScriptFeeRational(refBytes, pp.RefScriptFeePerByteRational(), pp.RefScriptSizeIncrement(), pp.RefScriptMultiplierRational())
	}
	ws := &tx.WitnessSet
	if ws.WsRedeemers.Len() == 0 {
		return cost, nil
	}
	if refBytes != 0 {
		versions, err := common.UsedPlutusVersions(tx, &state)
		if err != nil {
			return 0, err
		}
		models := make(map[string][]int64, len(versions))
		for version := range versions {
			name := fmt.Sprintf("PlutusV%d", version+1)
			if len(pp.CostModels[name]) == 0 {
				return 0, common.MissingCostModelError{Version: version}
			}
			models[name] = pp.CostModels[name]
		}
		hash, err := apollo.ComputeScriptDataHash(ws.WsRedeemers.Redeemers, ws.WsPlutusData.Items(), models)
		if err != nil {
			return 0, err
		}
		tx.Body.TxScriptDataHash = hash
	}
	execution, err := common.CalculateExecutionUnitsFee(tx, p.chain.prices)
	if err != nil {
		return 0, err
	}
	if cost < 0 || execution > uint64(math.MaxInt64-cost) {
		return 0, errors.New("script fee exceeds the transaction fee range")
	}
	return cost + int64(execution), nil
}

func (p *Tx) pricedWire(built *apollo.Apollo, floor, scripts int64, witnesses int) ([]byte, int64, error) {
	wire, err := built.GetTxCbor()
	if err != nil {
		return nil, 0, err
	}
	pp := &p.chain.Params
	size := len(wire) + witnesses
	if size > pp.MaxTxSize {
		return nil, 0, fmt.Errorf("signed transaction size %d exceeds max_tx_size %d", size, pp.MaxTxSize)
	}
	linear, err := common.CalculateMinFee(size, uint(pp.MinFeeCoefficient), uint(pp.MinFeeConstant))
	if err != nil || linear > uint64(math.MaxInt64-scripts) {
		return nil, 0, errors.New("transaction fee exceeds the supported range")
	}
	return wire, max(floor, int64(linear)+scripts), nil
}

func (p *Tx) minFee(built *apollo.Apollo, floor int64) (int64, error) {
	tx := built.GetTx()
	scripts, err := p.inputCosts(tx)
	if err != nil {
		return 0, err
	}
	_, fee, err := p.pricedWire(built, floor, scripts, signingBytes(tx, p.chain.Address.PaymentKeyHash()))
	return fee, err
}

// Apollo reserves a wallet witness in addition to the named signers. Refund
// the duplicate to change, never to a recipient. Reprice if the CBOR width
// changes. The caller evaluates this exact body after the adjustment.
func (p *Tx) finalWire(built *apollo.Apollo, floor int64) ([]byte, error) {
	tx := built.GetTx()
	body := &tx.Body
	scripts, err := p.inputCosts(tx)
	if err != nil {
		return nil, err
	}
	witnesses := signingBytes(tx, p.chain.Address.PaymentKeyHash())
	for range 3 {
		wire, wanted, err := p.pricedWire(built, floor, scripts, witnesses)
		if err != nil {
			return nil, err
		}
		if body.TxFee == uint64(wanted) {
			return wire, nil
		}
		index := p.changeIndex(built)
		if index < 0 {
			return nil, errors.New("the transaction needs another input to pay the fee and return change")
		}
		change := &body.TxOutputs[index]
		coin := &change.OutputAmount.Amount
		if body.TxFee > math.MaxUint64-*coin || *coin+body.TxFee < uint64(wanted) {
			return nil, errors.New("insufficient change to pay the signed transaction fee")
		}
		*coin = *coin + body.TxFee - uint64(wanted)
		minimum, err := apollo.MinLovelacePostAlonzo(change, p.chain.Params.CoinsPerUtxoByteValue())
		if err != nil {
			return nil, err
		}
		if *coin < uint64(minimum) {
			return nil, errors.New("the signed transaction fee leaves change below the ledger minimum")
		}
		body.TxFee = uint64(wanted)
		// Keep the higher fee if the width would alternate at a boundary.
		floor = wanted
	}
	return nil, errors.New("signed transaction fee did not converge")
}
