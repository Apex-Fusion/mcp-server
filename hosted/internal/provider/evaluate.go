package provider

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// Evaluate obtains execution budgets for a transaction without submitting it.
func (c *Client) Evaluate(ctx context.Context, tx []byte) (map[common.RedeemerKey]common.ExUnits, error) {
	const method = "evaluateTransaction"
	params := struct {
		Transaction struct {
			CBOR string `json:"cbor"`
		} `json:"transaction"`
	}{}
	params.Transaction.CBOR = hex.EncodeToString(tx)
	rows, err := rpc[[]struct {
		Validator struct {
			Purpose string  `json:"purpose"`
			Index   *uint32 `json:"index"`
		} `json:"validator"`
		Budget struct {
			Memory *int64 `json:"memory"`
			CPU    *int64 `json:"cpu"`
		} `json:"budget"`
	}](ctx, c, method, params)
	if err != nil {
		return nil, err
	}
	units := make(map[common.RedeemerKey]common.ExUnits, len(rows))
	for _, row := range rows {
		tag, ok := redeemerTag(row.Validator.Purpose)
		if !ok || row.Validator.Index == nil || row.Budget.Memory == nil || row.Budget.CPU == nil ||
			*row.Budget.Memory < 0 || *row.Budget.CPU < 0 {
			observe.Fail(ctx)
			return nil, fmt.Errorf("%s: invalid validator budget", ogmiosOperation(method))
		}
		key := common.RedeemerKey{Tag: tag, Index: *row.Validator.Index}
		if _, exists := units[key]; exists {
			observe.Fail(ctx)
			return nil, fmt.Errorf("%s: duplicate validator budget", ogmiosOperation(method))
		}
		units[key] = common.ExUnits{Memory: *row.Budget.Memory, Steps: *row.Budget.CPU}
	}
	return units, nil
}

func redeemerTag(purpose string) (common.RedeemerTag, bool) {
	switch purpose {
	case "spend":
		return common.RedeemerTagSpend, true
	case "mint":
		return common.RedeemerTagMint, true
	case "publish", "cert":
		return common.RedeemerTagCert, true
	case "withdraw", "reward":
		return common.RedeemerTagReward, true
	case "vote", "voting":
		return common.RedeemerTagVoting, true
	case "propose", "proposing":
		return common.RedeemerTagProposing, true
	case "guard", "guarding", "observe":
		return common.RedeemerTagGuarding, true
	default:
		return 0, false
	}
}
