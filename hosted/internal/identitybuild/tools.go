package identitybuild

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	toolPrefix  = "vector_build_identity_"
	partyTip    = `A record needs at least one Accountable Party that covers the validity window (for example { role: "Accountable", signer: "controller" })`
	feeTip      = "The wallet needs about 1 AP3X for the fee and one pure AP3X output of at least 5 AP3X as collateral"
	recordTip   = "vector_resolve_did { did } shows the record: its controller, keys, parties (in order, from index 0), holds, status and pending recovery"
	guardianTip = "Each named guardian needs the recover right and a period that covers the validity window"
)

type registry struct {
	tools map[string]server.Handler
	node  *provider.Client
	d     *deployment.Deployment
}

// Register installs all keyless identity registry transaction builders.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	r := registry{tools, c, d}
	addTool(r, "register", "build identity registration", []string{
		partyTip,
		"The wallet needs the deposit plus about 1 AP3X for the fee, and one pure AP3X output of at least 5 AP3X as collateral",
		"vector_signer_get_public_key shows the public key of your signer, for controller and keys",
	}, func(b *builder, in registerInput) (string, error) {
		result, err := b.buildRegister(in)
		if err != nil {
			return "", err
		}
		return b.registrationText(in, result)
	})
	addTool(r, "adopt", "build identity adoption", []string{
		"Only records on the adoption allowlist (legacy records minted before the cutoff slot) can adopt; the legacy owner key must sign",
		"Without proof, the server reads the allowlist from VECTOR_IDENTITY_ALLOWLIST_URL; pass proof when it has none",
		partyTip,
		"The wallet needs the deposit, the 10 AP3X owner output (it returns to the wallet when the wallet is the owner), about 1 AP3X for the fee, and one pure AP3X output of at least 5 AP3X as collateral",
	}, func(b *builder, in adoptInput) (string, error) {
		result, err := b.buildAdopt(in)
		if err != nil {
			return "", err
		}
		return b.adoptionText(result)
	})
	addSpendTool(r, "update", "build identity update", (*builder).buildUpdate,
		recordTip, "Each new key, each new or changed party and each party removed without an ended notice signs in turn after the controller", feeTip)
	addSpendTool(r, "end_subagents", "build end of subagents", func(b *builder, in recordInput) (spendResult, error) { return b.buildSpend(in, endSubagents) },
		"vector_get_agent_profile { agent_id } shows the record and its controller key", feeTip)
	addSpendTool(r, "change_controller", "build controller change", func(b *builder, in controllerInput) (spendResult, error) {
		return b.buildSpend(in.recordInput, func(current identity.Entry, _ validity) (spendPlan, error) {
			return changeController(current, in.NewController)
		})
	}, recordTip, "The current and the new controller keys both sign", feeTip)
	addSpendTool(r, "suspend", "build suspension", (*builder).buildSuspend,
		recordTip, "A party acts only with the suspend right and while its period covers the validity window", feeTip)
	addSpendTool(r, "unsuspend", "build unsuspension", (*builder).buildUnsuspend,
		recordTip, "Only the author of a hold lifts it, and it signs", feeTip)
	addSpendTool(r, "revoke", "build revocation", (*builder).buildRevoke,
		recordTip, "A party acts only with the revoke right and while its period covers the validity window; it names no successor", feeTip)
	addSpendTool(r, "retire", "build retirement", (*builder).buildRetire,
		recordTip, "The controller signs; a successor must be a live record without a parent", feeTip)
	addSpendTool(r, "reclaim", "build reclaim", func(b *builder, in recordInput) (spendResult, error) { return b.buildSpend(in, reclaim) },
		recordTip, "Only a Revoked or Retired record can be reclaimed; its controller signs", feeTip)
	addSpendTool(r, "set_successor", "build successor", (*builder).buildSetSuccessor,
		recordTip, "A record names its successor once; the successor must be live and have no parent", feeTip)
	addSpendTool(r, "recovery_start", "build recovery start", func(b *builder, in recoveryStartInput) (spendResult, error) {
		return b.buildSpend(in.recordInput, func(current identity.Entry, w validity) (spendPlan, error) {
			return recoveryStart(current, w, in.NewController, in.Guardians)
		})
	}, recordTip, guardianTip, feeTip)
	addSpendTool(r, "recovery_cancel", "build recovery cancel", func(b *builder, in recoveryInput) (spendResult, error) {
		return b.buildSpend(in.recordInput, func(current identity.Entry, w validity) (spendPlan, error) {
			return recoveryCancel(current, w, in.Guardians)
		})
	}, recordTip, guardianTip, feeTip)
	addSpendTool(r, "recovery_complete", "build recovery completion", func(b *builder, in recordInput) (spendResult, error) { return b.buildSpend(in, recoveryComplete) },
		recordTip, "The recovery completes only when its effective_after is at or before the start of the validity window", feeTip)
}

func addTool[T any](r registry, name, failure string, tips []string, run func(*builder, T) (string, error)) {
	r.tools[toolPrefix+name] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		if r.d == nil {
			return render.Failure(failure, errors.New(deployment.NotConfigured), tips...), nil
		}
		var input T
		if err := json.Unmarshal(raw, &input); err != nil {
			return "", err
		}
		b := builder{ctx: ctx, node: r.node, deployment: r.d, now: time.Now().UnixMilli()}
		text, err := run(&b, input)
		if err != nil {
			return render.Failure(failure, err, tips...), nil
		}
		return text, nil
	}
}

func addSpendTool[T any](r registry, name, failure string, build func(*builder, T) (spendResult, error), tips ...string) {
	addTool(r, name, failure, tips, func(b *builder, input T) (string, error) {
		result, err := build(b, input)
		if err != nil {
			return "", err
		}
		return b.spendText(result)
	})
}

func (b *builder) buildSuspend(in suspendInput) (spendResult, error) {
	actor, err := actorFrom(in.Actor)
	if err != nil {
		return spendResult{}, err
	}
	reason, err := reasonFrom(in.Reason, 6)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(in.recordInput, func(current identity.Entry, window validity) (spendPlan, error) {
		return planSuspend(current, window, actor, reason, in.Days, in.Until)
	})
}

func (b *builder) buildUnsuspend(in unsuspendInput) (spendResult, error) {
	author, err := unsuspendAuthor(in.Author)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(in.recordInput, func(current identity.Entry, window validity) (spendPlan, error) {
		return planUnsuspend(current, window, author)
	})
}

func (b *builder) buildRevoke(in revokeInput) (spendResult, error) {
	actor, err := actorFrom(in.Actor)
	if err != nil {
		return spendResult{}, err
	}
	reason, err := reasonFrom(in.Reason, 0)
	if err != nil {
		return spendResult{}, err
	}
	successor, err := optionalID(in.Successor)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(in.recordInput, func(current identity.Entry, w validity) (spendPlan, error) {
		return b.planRevoke(current, w, actor, reason, (*int64)(in.InvalidFrom), successor)
	})
}

func (b *builder) buildRetire(in retireInput) (spendResult, error) {
	successor, err := optionalID(in.Successor)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(in.recordInput, func(current identity.Entry, w validity) (spendPlan, error) {
		return b.planRetire(current, w, successor, in.TakeDeposit)
	})
}

func (b *builder) buildSetSuccessor(in successorInput) (spendResult, error) {
	successor, err := ledger.Identifier(in.Successor)
	if err != nil {
		return spendResult{}, err
	}
	return b.buildSpend(in.recordInput, func(current identity.Entry, _ validity) (spendPlan, error) {
		return b.setSuccessor(current, successor)
	})
}
