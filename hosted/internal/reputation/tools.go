// Package reputation builds unsigned Module-3 stake transactions and reads current stakes.
package reputation

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

// Register installs the six handlers for the identity-era reputation deployment.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	for _, tool := range []struct {
		suffix, operation string
		tips              []string
		exit              bool
		run               func(*builder, buildRequest) (string, error)
	}{
		{"_open", "build stake opening", []string{
			"did must be an identity DID (did:vector:<64 hex>) whose record is Active and lists each capability (vector_get_agent_profile shows them)",
			"The owner key must be the record's controller key or a key it lists with the transaction purpose",
			"When an opening output already names the agent, pass it to vector_build_reputation_stake as opening_ref; allow_second_opening builds another one",
			"The wallet needs the opening output, the stake (the module minimum, 10 AP3X, or more), about 1.5 AP3X of fees for the two steps, and one pure 5 AP3X output as collateral for step 2",
		}, false, (*builder).open},
		{"", "build reputation stake", []string{
			"opening_ref must be the confirmed output of vector_build_reputation_stake_open for the same agent (vector_await_transaction waits for it)",
			"The agent record must be Active over the whole validity window and list each capability; a smaller valid_minutes keeps the window short",
			"The owner key (owner_key_hash, else the owner that the opening output names) must be the record's controller key or a key it lists with the transaction purpose, and both that key and the controller must sign",
			"The wallet needs the stake plus about 1 AP3X for the fee, and one pure 5 AP3X output as collateral",
		}, false, (*builder).create},
		{"_increase", "build stake increase", []string{
			"The agent must already have a stake (vector_get_reputation_stake shows it); name it with stake_ref when there is more than one",
			"The record must be Active over the validity window and list each capability that the stake backs; if it dropped one, change the staked capabilities first with vector_build_reputation_stake_update_capabilities",
			"The stake's owner key and the agent's controller key must both sign",
		}, false, func(b *builder, a buildRequest) (string, error) { return b.change(a, increase) }},
		{"_update_capabilities", "build capability update", []string{
			"The cooldown (stake_cooldown) must be over: it counts from the last change of the stake (the refusal gives the time)",
			"Each capability must be one that the agent's record lists, and the record must be Active over the validity window",
			"No open challenge may lock the stake",
		}, false, func(b *builder, a buildRequest) (string, error) { return b.change(a, updateCapabilities) }},
		{"_decrease", "build stake decrease", []string{
			"The cooldown (stake_cooldown) must be over: it counts from the last change of the stake (the refusal gives the time)",
			"At least the module minimum stays in the stake, and no open challenge may lock it",
			"The agent's controller key must sign; the wallet pays the fee and gives a pure 5 AP3X output as collateral",
		}, true, func(b *builder, a buildRequest) (string, error) { return b.change(a, decrease) }},
	} {
		tools["vector_build_reputation_stake"+tool.suffix] = func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a buildRequest
			if err := json.Unmarshal(raw, &a); err != nil {
				return render.Failure(tool.operation, err, tool.tips...), nil
			}
			b, err := newBuilder(ctx, c, d, a, time.Now().UnixMilli(), tool.exit)
			if err == nil {
				var text string
				text, err = tool.run(b, a)
				if err == nil {
					return text, nil
				}
			}
			return render.Failure(tool.operation, err, tool.tips...), nil
		}
	}
	tools["vector_get_reputation_stake"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var a struct {
			DIDs []string `json:"dids"`
		}
		err := json.Unmarshal(raw, &a)
		if err == nil {
			_, err = assertVectorMainnet(ctx, c)
		}
		if err == nil {
			var agents []agentStakes
			agents, err = readStakes(ctx, c, a.DIDs)
			if err == nil {
				return stakesText(agents)
			}
		}
		return render.Failure("read reputation stakes", err,
			"dids must be identity DIDs (did:vector:<64 hex>), at most 50",
			"The read needs the Koios indexer and a node on Vector mainnet",
		), nil
	}
}

const minimumStays = "The owner cannot withdraw the module minimum."

func ada(lovelace int64) string   { return render.Units(lovelace) + " AP3X" }
func units(lovelace int64) string { return strconv.FormatInt(lovelace, 10) }
func quoted(s string) string      { return "`" + s + "`" }

func capabilitiesLine(caps []string) string {
	var line strings.Builder
	for i, cap := range caps {
		if i > 0 {
			line.WriteString(", ")
		}
		line.WriteByte('`')
		line.WriteString(render.Cell(cap, 80))
		line.WriteByte('`')
	}
	return line.String()
}

func (b *builder) openText(built builtOutput, datum stakeDatum, amount int64, kept bool, others []string, more int) (string, error) {
	caps := capabilitiesText(datum.capabilities)
	facts := [][2]string{
		{"Step", "1 of 2, the opening output (step 2 is vector_build_reputation_stake)"},
		{"Opening ref (after submit)", quoted(built.ref)},
		{"Agent", quoted(b.did)},
		{"Owner key", quoted(datum.owner)},
		{"Capabilities", capabilitiesLine(caps)},
		{"Locked", ada(built.lovelace) + " at the reputation address. Only step 2 can spend it; when step 2 never runs, it stays locked"},
	}
	if len(others) > 0 {
		references := "`" + strings.Join(others, "`, `") + "`"
		if more > 0 {
			references += fmt.Sprintf(" and %d more", more)
		}
		facts = append(facts, [2]string{"Other opening outputs", references + " (each locks its AP3X until a CreateStake spends it)"})
	}
	keptText := "yes"
	var note string
	if !kept {
		keptText = "no"
		note = "**Warning:** no pure 5 AP3X output was kept aside; step 2 runs a script and needs one as collateral, so make sure the wallet still has one afterwards.\n\n"
	}
	facts = append(facts, [2]string{"Collateral kept aside", keptText},
		[2]string{"Stake for step 2", ada(amount) + " (the wallet was checked for this amount)"},
		[2]string{"Step 2 needs", "the controller key of the agent and the owner key to sign, and the record to be Active over its window"},
	)
	ap3x := float64(amount) / 1_000_000
	note += fmt.Sprintf("Once it confirms, call vector_build_reputation_stake with opening_ref `%s`, the same did and capabilities, owner_key_hash `%s` and amount %s.", built.ref, datum.owner, strconv.FormatFloat(ap3x, 'f', -1, 64))
	return b.buildText("Reputation Stake Opening Built", facts, built, nil, map[string]any{
		"opening_ref": built.ref, "did": b.did, "owner_key_hash": datum.owner, "capabilities": caps, "lovelace": units(built.lovelace),
		"collateral_kept": kept, "other_openings": others, "other_openings_more": more,
		"step_2": map[string]any{"opening_ref": built.ref, "did": b.did, "capabilities": caps, "owner_key_hash": datum.owner, "amount": ap3x},
	}, note)
}

func (b *builder) createText(built builtOutput, datum stakeDatum, opening stakeOutput, controller, token string, ready int64, signers ledger.Signers) (string, error) {
	caps := capabilitiesText(datum.capabilities)
	facts := [][2]string{
		{"Step", "2 of 2, CreateStake"},
		{"Stake ref (after submit)", quoted(built.ref)},
		{"Agent", quoted(b.did)},
		{"Owner key", quoted(datum.owner)},
	}
	if datum.owner != opening.datum.owner {
		facts = append(facts, [2]string{"Owner differs from the opening output", fmt.Sprintf("the opening output named `%s`; the stake gets `%s`, because you passed owner_key_hash; the validator reads the owner of the stake, not the owner in the opening output", opening.datum.owner, datum.owner)})
	}
	facts = append(facts, [2]string{"Controller key", quoted(controller)},
		[2]string{"Capabilities", capabilitiesLine(caps)},
		[2]string{"Stake locked", fmt.Sprintf("%s with the stake token `%s`", ada(built.lovelace), token)},
		[2]string{"Consumes", fmt.Sprintf("the opening output `%s` (its AP3X return as change)", opening.ref)},
		[2]string{"Stake time (last_updated)", isoOrRaw(datum.updated)},
		[2]string{"Next change", fmt.Sprintf("a decrease or a capability update from %s (cooldown of %s h after last_updated)", isoOrRaw(ready), hours(ready-datum.updated))},
		[2]string{"Module minimum", ada(b.refs.minimum) + ". " + minimumStays},
	)
	return b.buildText("Reputation Stake Built", facts, built, signers, map[string]any{
		"stake_ref": built.ref, "stake_id": datum.stakeID, "opening_ref": opening.ref, "did": b.did,
		"owner_key_hash": datum.owner, "opening_owner_key_hash": opening.datum.owner, "controller_key_hash": controller,
		"capabilities": caps, "stake_lovelace": units(built.lovelace), "token_unit": token, "last_updated": datum.updated,
		"ready_at": ready, "min_self_stake": units(b.refs.minimum),
	}, "")
}

func (b *builder) changeText(action ownerAction, built builtOutput, prior stakeOutput, plan continuation, controller string, ready int64, signers ledger.Signers) (string, error) {
	var title string
	facts := [][2]string{
		{"Stake ref (after submit)", fmt.Sprintf("`%s` (replaces `%s`)", built.ref, prior.ref)},
		{"Agent", quoted(b.did)},
	}
	data := map[string]any{
		"stake_ref": built.ref, "previous_ref": prior.ref, "stake_id": plan.datum.stakeID, "did": b.did,
		"stake_amount": units(plan.datum.amount), "controller_key_hash": controller, "last_updated": plan.datum.updated, "ready_at": ready,
	}
	switch action {
	case increase:
		title = "Reputation Stake Increase Built"
		facts = append(facts, [2]string{"Added", ada(b.amount)},
			[2]string{"Stake now", fmt.Sprintf("%s counted, %s in the output", ada(plan.datum.amount), ada(built.lovelace))},
			[2]string{"Owner key", quoted(plan.datum.owner)},
		)
		data["added_lovelace"], data["stake_lovelace"], data["owner_key_hash"] = units(b.amount), units(built.lovelace), plan.datum.owner
	case updateCapabilities:
		title = "Reputation Stake Capabilities Built"
		caps, before := capabilitiesText(plan.datum.capabilities), capabilitiesText(prior.datum.capabilities)
		facts = append(facts, [2]string{"Capabilities now", capabilitiesLine(caps)}, [2]string{"Capabilities before", capabilitiesLine(before)},
			[2]string{"Stake", ada(plan.datum.amount) + " counted, unchanged"}, [2]string{"Owner key", quoted(plan.datum.owner)},
		)
		data["capabilities"], data["previous_capabilities"], data["owner_key_hash"] = caps, before, plan.datum.owner
	case decrease:
		title = "Reputation Stake Decrease Built"
		payee := "the stake's owner key"
		if plan.payeeReason == "controller" {
			payee = "the agent's controller key, because the record no longer declares the owner key of the stake"
		}
		address := plan.payout.Receiver.String()
		facts = append(facts, [2]string{"Taken out", ada(b.amount)},
			[2]string{"Paid to", fmt.Sprintf("`%s` (key `%s`, %s)", address, plan.payee, payee)},
			[2]string{"Stake keeps", fmt.Sprintf("%s counted, %s in the output (module minimum %s)", ada(plan.datum.amount), ada(built.lovelace), ada(b.refs.minimum))},
		)
		data["taken_lovelace"], data["stake_lovelace"], data["payout_address"] = units(b.amount), units(built.lovelace), address
		data["payee_key_hash"], data["payee_reason"] = plan.payee, plan.payeeReason
	}
	facts = append(facts, [2]string{"Controller key", quoted(controller)},
		[2]string{"Stake time (last_updated)", isoOrRaw(plan.datum.updated)},
		[2]string{"Next change", "a decrease or a capability update from " + isoOrRaw(ready)},
	)
	return b.buildText(title, facts, built, signers, data, "")
}

func (b *builder) buildText(title string, facts [][2]string, built builtOutput, signers ledger.Signers, extra map[string]any, note string) (string, error) {
	signers.Add(b.wallet, ledger.WalletRole)
	return render.BuildText(title, facts, built.Build, b.lo, b.hi, signers, extra, note)
}
