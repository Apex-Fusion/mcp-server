package ledger

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/common/script"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

// Evaluate measures the Plutus execution units of an unsigned Conway draft.
// Resolved must include all spending and reference inputs. Collateral is not
// part of the script context. Apollo applies its own buffer to the result.
func Evaluate(ctx context.Context, tx []byte, resolved []common.Utxo, params backend.ProtocolParameters, startMS int64) (map[common.RedeemerKey]common.ExUnits, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	draft, err := conway.NewConwayTransactionFromCbor(tx)
	if err != nil {
		return nil, fmt.Errorf("decode evaluation transaction: %w", err)
	}
	state := &evaluationState{
		utxos:   make(map[evaluationInputKey]common.Utxo, len(resolved)),
		startMS: startMS,
	}
	for i, utxo := range resolved {
		if err := backend.ValidateAdditionalUtxo(utxo); err != nil {
			return nil, fmt.Errorf("resolved UTxO %d: %w", i, err)
		}
		state.utxos[evaluationKey(utxo.Id)] = utxo
	}

	// The script witness check leaves missing spending inputs to other ledger
	// rules. Check them here so even a draft with no redeemers fails closed.
	hasDatumHash := false
	for _, input := range draft.Inputs() {
		utxo, err := state.UtxoById(input)
		if err != nil {
			return nil, common.InputResolutionError{Input: input, Err: err}
		}
		hasDatumHash = hasDatumHash || utxo.Output.DatumHash() != nil
	}
	if err := common.ValidateScriptWitnesses(draft, state); err != nil {
		return nil, err
	}
	redeemers := &draft.WitnessSet.WsRedeemers
	if redeemers.Len() == 0 {
		return map[common.RedeemerKey]common.ExUnits{}, nil
	}
	if hasDatumHash {
		if err := common.ValidateRequiredSpendingDatums(draft, state); err != nil {
			return nil, err
		}
	}

	if params.ProtocolMajorVersion < int(common.ProtocolVersionConway) {
		return nil, fmt.Errorf("invalid Conway protocol major version %d", params.ProtocolMajorVersion)
	}
	costModels := map[uint][]int64{
		0: params.CostModels["PlutusV1"],
		1: params.CostModels["PlutusV2"],
		2: params.CostModels["PlutusV3"],
	}
	if len(costModels[0]) == 0 || len(costModels[1]) == 0 || len(costModels[2]) == 0 {
		versions, err := common.UsedPlutusVersions(draft, state)
		if err != nil {
			return nil, err
		}
		for version := range versions {
			if len(costModels[version]) == 0 {
				return nil, common.MissingCostModelError{Version: version}
			}
		}
	}
	memory, err := evaluationLimit("max_tx_ex_mem", params.MaxTxExMem)
	if err != nil {
		return nil, err
	}
	steps, err := evaluationLimit("max_tx_ex_steps", params.MaxTxExSteps)
	if err != nil {
		return nil, err
	}

	// The draft's declared budgets may be zero. Run each script with the
	// protocol limit, then enforce the same limit on their combined use.
	budget := common.ExUnits{Memory: memory, Steps: steps}
	used, err := script.EvaluatePlutusScripts(draft, state, uint(params.ProtocolMajorVersion), costModels, 3, conway.EraNameConway, &budget)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	remaining := budget
	for key := range redeemers.Iter() {
		units, ok := used[key]
		if !ok {
			return nil, common.ExtraRedeemerError{RedeemerKey: key}
		}
		if units.Memory > remaining.Memory || units.Steps > remaining.Steps {
			return nil, fmt.Errorf("Plutus scripts exceed the transaction budget of %d memory and %d steps", budget.Memory, budget.Steps)
		}
		remaining.Memory -= units.Memory
		remaining.Steps -= units.Steps
	}
	return used, nil
}

func evaluationLimit(name, raw string) (int64, error) {
	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || limit <= 0 {
		return 0, fmt.Errorf("protocol parameter %s must be a positive integer, got %q", name, raw)
	}
	return limit, nil
}

type evaluationInputKey struct {
	hash  common.Blake2b256
	index uint32
}

func evaluationKey(input common.TransactionInput) evaluationInputKey {
	return evaluationInputKey{hash: input.Id(), index: input.Index()}
}

// The Conway script checks use only UTxoById and SlotToTime from LedgerState.
type evaluationState struct {
	common.LedgerState
	utxos   map[evaluationInputKey]common.Utxo
	startMS int64
}

func (s *evaluationState) UtxoById(input common.TransactionInput) (common.Utxo, error) {
	utxo, ok := s.utxos[evaluationKey(input)]
	if !ok {
		return common.Utxo{}, fmt.Errorf("UTxO %s not supplied", input)
	}
	return utxo, nil
}

func (s *evaluationState) SlotToTime(slot uint64) (time.Time, error) {
	const vectorSlotMS = 1000
	if s.startMS < 0 || slot > uint64((math.MaxInt64-s.startMS)/vectorSlotMS) {
		return time.Time{}, fmt.Errorf("slot %d has no representable Vector time", slot)
	}
	return time.UnixMilli(s.startMS + int64(slot)*vectorSlotMS), nil
}
