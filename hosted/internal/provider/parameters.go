package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// Parameters reads the current fee, size and execution limits from Ogmios.
func (c *Client) Parameters(ctx context.Context) (backend.ProtocolParameters, error) {
	p, _, err := c.BuildParameters(ctx)
	return p, err
}

// BuildParameters also keeps the exact execution prices for final fee
// calculation. Apollo takes floats, which can round at a lovelace boundary.
func (c *Client) BuildParameters(ctx context.Context) (backend.ProtocolParameters, common.ExUnitPrice, error) {
	if c.parameters == nil {
		return c.readBuildParameters(ctx)
	}
	snapshot, err := c.parameters.lookup(ctx, c)
	if err != nil {
		return backend.ProtocolParameters{}, common.ExUnitPrice{}, err
	}
	p, prices := snapshot.copy()
	return p, prices, nil
}

func (c *Client) readBuildParameters(ctx context.Context) (backend.ProtocolParameters, common.ExUnitPrice, error) {
	var prices common.ExUnitPrice
	const method = "queryLedgerState/protocolParameters"
	raw, err := rpc[wireParameters](ctx, c, method, nil)
	if err != nil {
		return backend.ProtocolParameters{}, prices, err
	}
	p, err := raw.parameters(&prices)
	if err != nil {
		observe.Fail(ctx)
		return backend.ProtocolParameters{}, prices, fmt.Errorf("%s: %w", ogmiosOperation(method), err)
	}
	return p, prices, nil
}

type wireParameters struct {
	MinFeeCoefficient         *int64      `json:"minFeeCoefficient"`
	MinFeeConstant            *lovelace   `json:"minFeeConstant"`
	MaxBlockSize              byteSize    `json:"maxBlockBodySize"`
	MaxBlockHeaderSize        byteSize    `json:"maxBlockHeaderSize"`
	MaxTxSize                 byteSize    `json:"maxTransactionSize"`
	MaxValSize                byteSize    `json:"maxValueSize"`
	StakeCredentialDeposit    *lovelace   `json:"stakeCredentialDeposit"`
	StakePoolDeposit          *lovelace   `json:"stakePoolDeposit"`
	MinPoolCost               *lovelace   `json:"minStakePoolCost"`
	CollateralPercentage      *int        `json:"collateralPercentage"`
	MaxCollateralInputs       *int        `json:"maxCollateralInputs"`
	MinUTxODepositCoefficient *uint64     `json:"minUtxoDepositCoefficient"`
	CoinsPerUTxOByte          *uint64     `json:"coinsPerUtxoByte"`
	MaxRefScripts             byteSize    `json:"maxReferenceScriptsSize"`
	MaxRefScriptsPerTx        byteSize    `json:"maxReferenceScriptsSizePerTransaction"`
	ScriptExecutionPrices     wirePrices  `json:"scriptExecutionPrices"`
	Prices                    wirePrices  `json:"prices"`
	MaxTxExecution            wireExUnits `json:"maxExecutionUnitsPerTransaction"`
	MaxBlockExecution         wireExUnits `json:"maxExecutionUnitsPerBlock"`
	Version                   struct {
		Major int `json:"major"`
		Minor int `json:"minor"`
	} `json:"version"`
	MinFeeReferenceScripts struct {
		Base       *wireRational `json:"base"`
		Range      byteSize      `json:"range"`
		Multiplier *wireRational `json:"multiplier"`
	} `json:"minFeeReferenceScripts"`
	PlutusCostModels map[string][]int64 `json:"plutusCostModels"`
	CostModels       map[string][]int64 `json:"costModels"`
}

type wirePrices struct {
	Memory *wireRational `json:"memory"`
	CPU    *wireRational `json:"cpu"`
	Steps  *wireRational `json:"steps"`
}

type wireExUnits struct {
	Memory uint64 `json:"memory"`
	CPU    uint64 `json:"cpu"`
}

func (w wireParameters) parameters(prices *common.ExUnitPrice) (backend.ProtocolParameters, error) {
	coins := w.MinUTxODepositCoefficient
	if coins == nil {
		coins = w.CoinsPerUTxOByte
	}
	mem, cpu := w.ScriptExecutionPrices.Memory, w.ScriptExecutionPrices.CPU
	if mem == nil {
		mem = w.Prices.Memory
	}
	if cpu == nil {
		cpu = w.Prices.Steps
	}
	if w.MinFeeCoefficient == nil || *w.MinFeeCoefficient < 0 || w.MinFeeConstant == nil || *w.MinFeeConstant > math.MaxInt64 ||
		w.MaxTxSize <= 0 || w.MaxValSize <= 0 || w.StakeCredentialDeposit == nil || w.StakePoolDeposit == nil ||
		coins == nil || w.CollateralPercentage == nil || *w.CollateralPercentage < 0 || w.MaxCollateralInputs == nil || *w.MaxCollateralInputs < 0 ||
		mem == nil || cpu == nil || w.MaxTxExecution.Memory == 0 || w.MaxTxExecution.CPU == 0 || w.Version.Major < 0 || w.Version.Minor < 0 {
		return backend.ProtocolParameters{}, errors.New("missing or invalid protocol parameters")
	}
	prices.MemPrice = &cbor.Rat{Rat: mem.Rat}
	prices.StepPrice = &cbor.Rat{Rat: cpu.Rat}
	priceMem, _ := mem.Float64()
	priceStep, _ := cpu.Float64()
	if math.IsInf(priceMem, 0) || math.IsInf(priceStep, 0) {
		return backend.ProtocolParameters{}, errors.New("execution price out of range")
	}

	models := w.PlutusCostModels
	if models == nil {
		models = w.CostModels
	}
	costModels := make(map[string][]int64, 3)
	for _, names := range [][2]string{{"PlutusV1", "plutus:v1"}, {"PlutusV2", "plutus:v2"}, {"PlutusV3", "plutus:v3"}} {
		if model := models[names[0]]; len(model) > 0 {
			costModels[names[0]] = model
		} else if model := models[names[1]]; len(model) > 0 {
			costModels[names[0]] = model
		}
	}
	if len(costModels) == 0 {
		return backend.ProtocolParameters{}, errors.New("no Plutus cost models")
	}

	p := backend.ProtocolParameters{
		MinFeeCoefficient:    *w.MinFeeCoefficient,
		MinFeeConstant:       int64(*w.MinFeeConstant),
		MaxBlockSize:         int(w.MaxBlockSize),
		MaxBlockHeaderSize:   int(w.MaxBlockHeaderSize),
		MaxTxSize:            int(w.MaxTxSize),
		MaxValSize:           strconv.Itoa(int(w.MaxValSize)),
		KeyDeposits:          strconv.FormatUint(uint64(*w.StakeCredentialDeposit), 10),
		PoolDeposits:         strconv.FormatUint(uint64(*w.StakePoolDeposit), 10),
		PriceMem:             priceMem,
		PriceStep:            priceStep,
		MaxTxExMem:           strconv.FormatUint(w.MaxTxExecution.Memory, 10),
		MaxTxExSteps:         strconv.FormatUint(w.MaxTxExecution.CPU, 10),
		CollateralPercent:    *w.CollateralPercentage,
		MaxCollateralInputs:  *w.MaxCollateralInputs,
		CoinsPerUtxoByte:     strconv.FormatUint(*coins, 10),
		ProtocolMajorVersion: w.Version.Major,
		ProtocolMinorVersion: w.Version.Minor,
		CostModels:           costModels,
		// Older Ogmios replies can omit the Conway reference-script fee base.
		MinFeeRefScriptCostPerByte: 15,
	}
	if w.MinPoolCost != nil {
		p.MinPoolCost = strconv.FormatUint(uint64(*w.MinPoolCost), 10)
	}
	if w.MaxBlockExecution.Memory != 0 {
		p.MaxBlockExMem = strconv.FormatUint(w.MaxBlockExecution.Memory, 10)
	}
	if w.MaxBlockExecution.CPU != 0 {
		p.MaxBlockExSteps = strconv.FormatUint(w.MaxBlockExecution.CPU, 10)
	}
	p.MaximumReferenceScriptsSize = int(w.MaxRefScriptsPerTx)
	if p.MaximumReferenceScriptsSize == 0 {
		p.MaximumReferenceScriptsSize = int(w.MaxRefScripts)
	}
	ref := w.MinFeeReferenceScripts
	p.MinFeeReferenceScriptsRange = int(ref.Range)
	if ref.Base != nil {
		p.MinFeeRefScriptCostPerByteRational = ref.Base.Rat
		p.MinFeeRefScriptCostPerByte, _ = ref.Base.Float64()
	}
	if ref.Multiplier != nil {
		p.MinFeeReferenceScriptsMultiplierRational = ref.Multiplier.Rat
	}
	return p, nil
}

// Lovelace amounts can be scalars, {lovelace:N} or {ada:{lovelace:N}}.
type lovelace uint64

func (n *lovelace) UnmarshalJSON(raw []byte) error {
	var amount json.Number
	if len(raw) > 0 && raw[0] == '{' {
		var obj struct {
			ADA struct {
				Lovelace json.Number `json:"lovelace"`
			} `json:"ada"`
			Lovelace json.Number `json:"lovelace"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return errors.New("invalid lovelace amount")
		}
		amount = obj.ADA.Lovelace
		if amount == "" {
			amount = obj.Lovelace
		}
	} else if err := json.Unmarshal(raw, &amount); err != nil {
		return errors.New("invalid lovelace amount")
	}
	value, err := strconv.ParseUint(amount.String(), 10, 64)
	if err != nil {
		return errors.New("invalid lovelace amount")
	}
	*n = lovelace(value)
	return nil
}

type byteSize int

func (n *byteSize) UnmarshalJSON(raw []byte) error {
	var size int
	if raw[0] == '{' {
		var obj struct {
			Bytes *int `json:"bytes"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil || obj.Bytes == nil {
			return errors.New("invalid byte count")
		}
		size = *obj.Bytes
	} else if err := json.Unmarshal(raw, &size); err != nil {
		return errors.New("invalid byte count")
	}
	if size < 0 {
		return errors.New("invalid byte count")
	}
	*n = byteSize(size)
	return nil
}

type wireRational struct{ *big.Rat }

func (r *wireRational) UnmarshalJSON(raw []byte) error {
	value := string(raw)
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &value); err != nil {
			return errors.New("invalid price")
		}
	}
	n, ok := new(big.Rat).SetString(value)
	if !ok || n.Sign() < 0 {
		return errors.New("invalid price")
	}
	r.Rat = n
	return nil
}
