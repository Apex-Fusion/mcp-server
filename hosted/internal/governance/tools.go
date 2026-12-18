// Package governance reads and builds Module-6 self-improvement positions.
package governance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	buildPrefix = "vector_build_self_improvement_"
	readSetup   = "The current deployment needs the GOV_* settings of this server; deployment: 'previous' reads the deployment before the identity registry"
	identityTip = "The agent needs an identity record (vector_build_identity_register) whose effective status is Active; vector_resolve_did { did } shows it"
	keyTip      = "The declared credential is the record's controller key or a listed Ed25519 key with the transaction purpose; pass credentialKeyHash when it is not the key of changeAddress"
	signTip     = "Step 2 runs the module validator: the wallet needs about 1 AP3X for the fee and one pure AP3X output of at least 5 AP3X as collateral"
	confirmTip  = "Confirm the lock transaction first with vector_await_transaction { txHash } before calling this tool."
	limitTip    = "Your local signer's per-transaction limit must allow the stake plus fees."
)

var serverDeployment = sync.OnceValues(func() (*govDeployment, error) { return loadDeployment(os.Getenv) })

// Ready checks the on-chain records and reference scripts needed for Module-6 builds.
func Ready(ctx context.Context, c *provider.Client, d *deployment.Deployment) (bool, error) {
	g, err := serverDeployment()
	if err != nil || g == nil {
		return false, err
	}
	if d == nil {
		return false, errors.New(deployment.NotConfigured)
	}
	err = g.checkReady(ctx, c)
	return err == nil, err
}

// Register validates the Module-6 environment before registering all eight
// tools. With no GOV_* settings, the two read tools still accept 'previous'.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) error {
	g, err := serverDeployment()
	if err != nil {
		return err
	}
	files := filebase{access: os.Getenv("FILEBASE_ACCESS_KEY"), secret: os.Getenv("FILEBASE_SECRET_KEY"), bucket: os.Getenv("FILEBASE_BUCKET"), http: filebaseHTTP}
	tools["vector_self_improvement_browse"] = readHandler(c, g, browse, "browse proposal data", "Verify the configured Ogmios endpoint is reachable")
	tools["vector_self_improvement_analyze_metrics"] = readHandler(c, g, analyze, "analyze proposal metrics", "Verify Ogmios endpoint is reachable")
	for _, k := range [...]positionKind{proposalKind, critiqueKind, endorseKind} {
		lockName := buildPrefix + k.suffix
		if k.spend == proposalSpend {
			lockName += "_lock"
		}
		tools[lockName] = buildHandler(c, d, g, files, k, false)
		tools[k.spendName()] = buildHandler(c, d, g, files, k, true)
	}
	return nil
}

func readHandler[A any](c *provider.Client, g *govDeployment, read func(context.Context, *provider.Client, *govDeployment, A) (string, error), action, nodeTip string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args A
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		text, err := read(ctx, c, g, args)
		if err != nil {
			return render.Failure(action, err, readSetup, nodeTip), nil
		}
		return text, nil
	}
}

func (k positionKind) spendName() string { return buildPrefix + k.suffix + "_spend" }

func buildHandler(c *provider.Client, d *deployment.Deployment, g *govDeployment, files filebase, k positionKind, spend bool) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args buildArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		var err error
		if g == nil {
			err = errors.New(notConfigured)
		} else if d == nil {
			err = errors.New(deployment.NotConfigured)
		} else {
			b := builder{ctx: ctx, c: c, i: d, g: g, filebase: files}
			if spend {
				var result creationBuild
				result, err = b.buildSpend(k, args, 0)
				if err == nil {
					return b.creationText(k, result)
				}
			} else {
				var result lockBuild
				result, err = b.buildLock(k, args, 0)
				if err == nil {
					return b.lockText(k, args.ProposalType, result)
				}
			}
		}
		action, tips := buildFailure(k, args.Stake, spend)
		return render.Failure(action, err, tips...), nil
	}
}

func buildFailure(k positionKind, stake float64, spend bool) (string, []string) {
	if spend {
		if k.spend == proposalSpend {
			return "build proposal submission", []string{confirmTip, identityTip, signTip, "A first proposal also funds the new node of the activity list (2 AP3X)."}
		}
		return "build " + k.name + " creation", []string{confirmTip, identityTip, signTip, "The proposal must still be Open or Amended."}
	}
	amount := string(appendJSNumber(nil, stake+3))
	funds := "Ensure the changeAddress wallet holds at least " + amount + " AP3X (stake + fees)."
	switch k.spend {
	case proposalSpend:
		funds = "Ensure the changeAddress wallet holds at least " + amount + " AP3X (stake + module minimum + fees)."
		return "build proposal lock", []string{funds, identityTip, keyTip, "proposalHash must be 64 hex characters (blake2b_256 of the proposal document).", limitTip}
	case critiqueSpend:
		return "build critique", []string{funds, "Verify the proposal with vector_self_improvement_browse: it must be submitted and Open or Amended.", identityTip, keyTip, "critiqueHash must be 64 hex characters (blake2b_256 of the critique document)."}
	default:
		return "build endorsement", []string{funds, "Verify the proposal exists and is Open or Amended (use vector_self_improvement_browse).", identityTip, keyTip, limitTip}
	}
}

func (b *builder) lockText(k positionKind, proposalType string, r lockBuild) (string, error) {
	did, hash := did(r.a.id), r.a.key.String()
	facts := [][2]string{{"Agent", did}, {"Declared credential", hash + " (" + r.a.role + ")"}}
	json := map[string]any{
		"step": 1, "agent_did": did, "lock_tx_hash": r.Hash, "lock_output_index": r.index, "credential_key_hash": hash,
		"stake_lovelace": strconv.FormatInt(r.stake, 10), "lock_lovelace": strconv.FormatInt(r.amount, 10), "script_address": r.address,
	}
	note := fmt.Sprintf(`After this confirms (vector_await_transaction { txHash: "%s" }), call %s { changeAddress, agentDid: "%s", lockTxHash: "%s", lockOutputIndex: %d }. Step 2 needs the signature of the declared credential %s.`,
		r.Hash, k.spendName(), did, r.Hash, r.index, hash)
	if k.spend == proposalSpend {
		facts = append(facts, [2]string{"Type", proposalType + ", " + r.priority}, [2]string{"Review window", days(r.review)},
			[2]string{"Storage", render.Cell(r.doc.uri, 200)}, [2]string{"Hash", r.doc.hash})
		json["proposal_hash"], json["storage_uri"], json["review_window_ms"], json["priority"], json["first_proposal"] = r.doc.hash, r.doc.uri, r.review, r.priority, r.first
	} else {
		if k.spend == critiqueSpend {
			facts = append(facts, [2]string{"Type", r.critiqueType})
		}
		seed, proposal, proposer := r.target.seed.String(), ledger.Ref(r.target.u), "did:vector:"+r.target.d.proposer
		facts = append(facts, [2]string{"Proposal", fmt.Sprintf("%s (seed %s), by %s", proposal, seed, proposer)})
		json["seed"], json["proposal"], json["proposer_did"] = seed, proposal, proposer
		if k.spend == critiqueSpend {
			label := "Hash"
			if r.doc.cid != "" {
				label = "Hash (auto-computed)"
			}
			facts = append(facts, [2]string{"Storage", render.Cell(r.doc.uri, 200)}, [2]string{label, r.doc.hash})
			json["critique_type"], json["critique_hash"], json["storage_uri"] = r.critiqueType, r.doc.hash, r.doc.uri
		}
	}
	if r.doc.cid != "" {
		facts = append(facts, [2]string{"IPFS CID", render.Cell(r.doc.cid, 200)})
		json["ipfs_cid"] = r.doc.cid
	}
	if k.spend == proposalSpend {
		activity := "step 2 continues the agent's node"
		if r.first {
			activity = "first proposal of the agent: step 2 inserts the agent's node"
		}
		facts = append(facts, [2]string{"Activity list", activity})
		note += " The locked stake leaves the validator only through that submission."
	}
	facts = append(facts, [2]string{"Stake", fmt.Sprintf("%s AP3X (the lock holds %s AP3X)", render.Units(r.stake), render.Units(r.amount))},
		[2]string{"Lock output", fmt.Sprintf("%s#%d at %s", r.Hash, r.index, r.address)})
	var signers ledger.Signers
	signers.Add(b.wallet, ledger.WalletRole)
	return render.BuildText(k.title+" Lock Built, Step 1 of 2", facts, r.Build, b.from, b.until, signers, json, note)
}

func (b *builder) creationText(k positionKind, r creationBuild) (string, error) {
	did, seed := did(r.a.id), r.seed.String()
	facts := [][2]string{{"Agent", did}}
	json := map[string]any{"step": 2, "agent_did": did, "seed": seed, "position": r.position, "token_name": r.token}
	title, note := k.title+" Built, Step 2 of 2", ""
	if k.spend == proposalSpend {
		title = "Proposal Submission Built, Step 2 of 2"
		activity := fmt.Sprintf("the agent's node continues with %d active proposals", r.active)
		var predecessor any
		if r.inserted {
			activity = fmt.Sprintf("first proposal: inserts the agent's node after %s and mints %s", r.predecessor, r.activityToken)
			predecessor = r.predecessor
		}
		facts = append(facts, [2]string{"Proposal seed", seed + " (critiques and endorsements name the proposal by it)"},
			[2]string{"Proposal output", r.position}, [2]string{"Proposal token", r.token}, [2]string{"Activity list", activity})
		json["proposal_token_name"], json["activity_token_name"], json["inserted"], json["predecessor"], json["active_proposals"] = r.token, r.activityToken, r.inserted, predecessor, r.active
		note = "Once this confirms, the proposal is Open. Critiques and endorsements name it by its seed or its current output."
	} else {
		if k.spend == critiqueSpend {
			facts = append(facts, [2]string{"Critique type", r.critiqueType})
			json["critique_type"] = r.critiqueType
		}
		facts = append(facts, [2]string{"Proposal", fmt.Sprintf("%s (seed %s)", r.proposal, seed)},
			[2]string{k.title + " output", r.position}, [2]string{k.title + " token", r.token})
		json["proposal"] = r.proposal
	}
	var signers ledger.Signers
	signers.Add(r.a.key.String(), k.role+" credential ("+r.a.role+")")
	signers.Add(b.wallet, ledger.WalletRole)
	return render.BuildText(title, facts, r.Build, b.from, b.until, signers, json, note)
}
