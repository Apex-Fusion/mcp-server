package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	collateralTip = "The wallet needs about 1 AP3X for the fee and one pure output of at least 5 AP3X as collateral"
	flagTip       = "Pass ledger_decides: true to let the node judge the payment: the builder then skips its own checks of per_tx, total, the use checks, the delegator, the other assets of the vault, the value cap, the indexer listing and the listing rule (an advert that no supplier can claim then locks the vault funds until deliver_by)"
	gapTip        = "Pass ledger_decides: true to let the node judge a draft that lacks the parent delegation. The builder then does not refuse the gap, and it skips its other checks too; the answer shows the verdict of the node"
)

// Register adds the three unsigned builders and the read-only vault tool.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_build_vault_open"] = buildTool(c, d, buildOpen, func(err error) string {
		return render.Failure("build vault opening", err,
			"The owner must be the delegation's delegator; the delegation needs a value limit and must cover marketplace.hire.v1 on the escrow script",
			"The wallet needs the amount plus about 1 AP3X for the fee")
	})
	tools["vector_build_vault_pay"] = buildTool(c, d, buildPay, payFailure)
	tools["vector_build_vault_close"] = buildTool(c, d, buildClose, func(err error) string {
		return render.Failure("build vault close", err,
			"Only the owner can close a vault: its principal key, or the agent owner's controller key",
			collateralTip)
	})
	tools["vector_get_vault"] = tool(func(ctx context.Context, a getArgs) (string, error) {
		return getVault(ctx, c, d, a, time.Now().UnixMilli())
	}, func(err error) string {
		return render.Failure("read the vault", err,
			"The server needs the identity deployment values (VECTOR_IDENTITY_*) and a node and Koios that it can reach",
			"The node or Koios may be unreachable; retry in a minute",
			"A vault output reference changes with each payment: read by owner_key_hash or delegation to find the current one")
	})
}

func buildTool[T any](c *provider.Client, d *deployment.Deployment, run func(context.Context, *provider.Client, *deployment.Deployment, T, int64) (string, error), fail func(error) string) server.Handler {
	return tool(func(ctx context.Context, a T) (string, error) {
		return run(ctx, c, d, a, 0)
	}, fail)
}

func tool[T any](run func(context.Context, T) (string, error), fail func(error) string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var a T
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", err
		}
		text, err := run(ctx, a)
		if err != nil {
			return fail(err), nil
		}
		return text, nil
	}
}

func payFailure(err error) string {
	var verdict *nodeVerdict
	if errors.As(err, &verdict) {
		if verdict.refused {
			return refusedText(verdict)
		}
		return notEvaluatedText(verdict)
	}
	tips := []string{
		"The delegation must still be usable: its delegate Active and still listing the delegate key, its period running, and the payment within per_tx and the period's total",
		"The advert must be an identity-marketplace advert listed by the indexer (vector_marketplace_list_suppliers)",
		collateralTip,
	}
	var missing *impossible
	var gap gapRefusal
	var rule ruleRefusal
	var plan *marketplace.PlanRefusal
	switch {
	case errors.As(err, &missing):
		err = fmt.Errorf("The builder cannot build this payment, and it did not ask the node to evaluate it (reason: %s). %s", missing.reason, missing.cause)
	case errors.As(err, &gap):
		tips = append(tips, gapTip)
	case errors.As(err, &rule), errors.As(err, &plan) && plan.Fault == "value_cap":
		tips = append(tips, flagTip)
	}
	return render.Failure("build vault payment", err, tips...)
}
