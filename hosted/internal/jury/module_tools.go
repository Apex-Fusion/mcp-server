package jury

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	moduleWalletTip = "The wallet needs the stake plus about 3 AP3X for the fee and the change, and one pure AP3X output of at least 5 AP3X as collateral"
	moduleConfigTip = "The server reads the deployments from VECTOR_MODULE1_MANIFEST and VECTOR_JURY_MANIFESTS (file paths or https URLs of the manifests)"
)

type moduleWalletInput struct {
	Address string  `json:"changeAddress"`
	Minutes float64 `json:"valid_minutes"`
}

type moduleTools struct {
	c *provider.Client
	d *deployment.Deployment
}

// RegisterModule installs the Module-1 dispute and document tools.
func RegisterModule(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	m := moduleTools{c, d}
	tools["vector_build_module1_claim"] = runModuleTool("build Module-1 claim", m.claim,
		"The claimer DID must be Active, and your wallet key must be its controller or a listed key with the transaction purpose (vector_resolve_did shows them)",
		moduleWalletTip, moduleConfigTip)
	tools["vector_build_module1_challenge"] = runModuleTool("build Module-1 challenge", m.challenge,
		"The auditor DID must be Active, and your wallet key must be its controller or a listed key with the transaction purpose; the auditor cannot be the claimer",
		"The challenge must land before the challenge window of the claim ends", moduleWalletTip, moduleConfigTip)
	tools["vector_build_module1_withdraw_claim"] = runModuleTool("build Module-1 claim withdrawal", m.withdraw,
		"The claim must be Open: a claim that was challenged ends through its dispute (vector_get_jury_cases), not through a withdrawal",
		"The withdrawal starts after the end of the challenge window of the claim: the answer of vector_build_module1_claim gives the deadline",
		"Your wallet key must be the claimer credential of the claim: the key that built it",
		"The wallet needs about 1 AP3X for the fee and one pure AP3X output of at least 5 AP3X as collateral", moduleConfigTip)
	tools["vector_build_document_publish"] = runModuleTool("build document publish", func(ctx context.Context, raw json.RawMessage) (string, error) {
		return publishDocument(ctx, c, raw)
	}, fmt.Sprintf("A document is UTF-8 text of at most %d bytes; publish a larger one at an https URI and give its URI and hash instead", maxDocumentBytes),
		"The wallet needs about 1 AP3X for the fee")
	tools["vector_get_document"] = runModuleTool("read document", func(ctx context.Context, raw json.RawMessage) (string, error) {
		return getDocument(ctx, c, raw)
	}, "A vector-tx: document is readable after its transaction is on chain and Koios has it (about a minute)",
		"An https document must answer HTTP 200 without a redirect")
}

func runModuleTool(action string, call server.Handler, tips ...string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		text, err := call(ctx, raw)
		if err != nil {
			return render.Failure(action, err, tips...), nil
		}
		return text, nil
	}
}

func (s moduleTools) configured(ctx context.Context) (Module1Deployment, error) {
	sources, err := serverSources()
	if err != nil {
		return Module1Deployment{}, err
	}
	if sources.Module1 == "" {
		return Module1Deployment{}, errors.New(module1NotConfigured)
	}
	cfg, err := loadConfig(ctx, s.c, s.d)
	if err != nil {
		return Module1Deployment{}, err
	}
	return requireModule1(cfg)
}

func moduleDocumentHash(ctx context.Context, c *provider.Client, uri string, given *string, what string) (string, string, error) {
	if given != nil {
		return strings.ToLower(*given), "", nil
	}
	doc, err := readDocument(ctx, c, uri)
	if err != nil {
		return "", "", fmt.Errorf("The %s hash is not given and the %s document cannot be read from %.120q (%v). Wait until the publish transaction is on chain, or give the hash.", what, what, uri, err)
	}
	return doc.hash, " (read from the URI)", nil
}

func moduleWindowMinutes(ms int64) int64 { return int64(math.Round(float64(ms) / 60_000)) }

func (s moduleTools) claim(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		moduleWalletInput
		Agent           string      `json:"agent"`
		URI             string      `json:"claim_uri"`
		Hash            *string     `json:"claim_hash"`
		Type            string      `json:"claim_type"`
		Stake           json.Number `json:"stake"`
		ChallengeWindow *float64    `json:"challenge_window_minutes"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	m, err := s.configured(ctx)
	if err != nil {
		return "", err
	}
	agent, err := ledger.Identifier(args.Agent)
	if err != nil {
		return "", err
	}
	stake, err := apexLovelace(args.Stake)
	if err != nil {
		return "", err
	}
	uri := strings.TrimSpace(args.URI)
	hash, fromURI, err := moduleDocumentHash(ctx, s.c, args.URI, args.Hash, "claim")
	if err != nil {
		return "", err
	}
	b, err := buildModuleClaim(ctx, s.c, m, args.moduleWalletInput, agent, hash, uri, args.Type, stake, 0, args.ChallengeWindow)
	if err != nil {
		return "", err
	}
	return b.result(m, args.Type, args.URI, uri, fromURI)
}

func (b moduleClaimBuild) result(m Module1Deployment, typ, displayURI, uri, fromURI string) (string, error) {
	hash, stake := b.datum.ClaimHash, b.datum.StakeAmount
	out := fmt.Sprintf("%s#%d", b.Hash, b.output)
	did := "did:vector:" + b.datum.ClaimerDID
	deadline := b.datum.SubmittedAt + b.datum.ChallengeWindow
	return b.text("Module-1 Claim Built", moduleClaimerRole, [][2]string{
		{"Claim token", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again)", b.token, b.seed)},
		{"Claim output", fmt.Sprintf("%s at %s, %s (the stake)", out, m.Claim.Address, ada(stake))},
		{"Claimer", did},
		{"Claim document", fmt.Sprintf("%s, hash %s%s", render.Cell(displayURI, 300), hash, fromURI)},
		{"Claim type", render.Cell(typ, 64)},
		{"Challenge window", fmt.Sprintf("%d min, from %s to %s", moduleWindowMinutes(b.datum.ChallengeWindow), render.ISO(b.datum.SubmittedAt), render.ISO(deadline))},
	}, map[string]any{
		"claim_token": b.token, "claim_utxo": out, "claimer_did": did, "claim_hash": hash, "claim_uri": uri,
		"claim_type": typ, "stake_lovelace": units(stake), "submitted_at": b.datum.SubmittedAt, "challenge_window_ms": b.datum.ChallengeWindow,
		"challenge_deadline": deadline, "seed": b.seed, "default_window_ms": defaultChallengeWindow(m),
	}, fmt.Sprintf("Anybody can challenge the claim until %s (vector_build_module1_challenge). Without a challenge, the claimer can withdraw the stake after that time (vector_build_module1_withdraw_claim).", render.ISO(deadline)))
}

func (s moduleTools) challenge(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		moduleWalletInput
		Agent string      `json:"agent"`
		Claim string      `json:"claim"`
		URI   string      `json:"evidence_uri"`
		Hash  *string     `json:"evidence_hash"`
		Stake json.Number `json:"stake"`
		Hours *float64    `json:"resolution_deadline_hours"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	m, err := s.configured(ctx)
	if err != nil {
		return "", err
	}
	agent, err := ledger.Identifier(args.Agent)
	if err != nil {
		return "", err
	}
	stake, err := apexLovelace(args.Stake)
	if err != nil {
		return "", err
	}
	name, err := namedModuleClaim(args.Claim)
	if err != nil {
		return "", err
	}
	resolution := m.Protocol.ResolutionDeadline
	if args.Hours != nil {
		resolution = int64(math.Round(*args.Hours*3600)) * 1000
	}
	uri := strings.TrimSpace(args.URI)
	hash, fromURI, err := moduleDocumentHash(ctx, s.c, args.URI, args.Hash, "evidence")
	if err != nil {
		return "", err
	}
	b, err := buildModuleChallenge(ctx, s.c, m, args.moduleWalletInput, agent, name, hash, uri, stake, resolution, 0)
	if err != nil {
		return "", err
	}
	return b.result(m, args.URI, uri, fromURI)
}

func (b moduleChallengeBuild) result(m Module1Deployment, displayURI, uri, fromURI string) (string, error) {
	hash, stake, resolution := b.datum.EvidenceHash, b.datum.StakeAmount, b.datum.ResolutionDeadline
	out := fmt.Sprintf("%s#%d", b.Hash, b.output)
	claimOut := fmt.Sprintf("%s#%d", b.Hash, b.claimOutput)
	claimer := "did:vector:" + b.claim.datum.ClaimerDID
	auditor := "did:vector:" + b.datum.AuditorDID
	deadline := b.datum.ChallengedAt + resolution
	short := resolution < moduleJuryTime
	note := "The relay opens a jury case for the challenge (about 30 minutes after it), and the jurors vote. vector_get_jury_cases { challenge } shows the case, the ballots and the tally."
	if short {
		note = "WARNING: the resolution deadline is shorter than 6 h 10 min. The jury cannot decide in that time (2 h commit, 2 h reveal, 2 h margin and time for the relay), so the relay resolves the challenge as Inconclusive at once (Module-1 jury specification, Section 12.2). Give at least 6.2 hours for a jury decision."
	}
	return b.text("Module-1 Challenge Built", moduleAuditorRole, [][2]string{
		{"Challenge token", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again)", b.token, b.seed)},
		{"Challenge output", fmt.Sprintf("%s at %s, %s (the stake), state PendingOracle", out, m.Challenge.Address, ada(stake))},
		{"Claim", fmt.Sprintf("%s of %s, stake %s: %s is spent into %s (state Challenged)", b.claim.token, claimer, ada(b.claim.datum.StakeAmount), b.datum.ClaimRef, claimOut)},
		{"Auditor", auditor},
		{"Evidence document", fmt.Sprintf("%s, hash %s%s", render.Cell(displayURI, 300), hash, fromURI)},
		{"Resolution deadline", fmt.Sprintf("%g h after %s: %s", math.Round(float64(resolution)/36_000)/100, render.ISO(b.datum.ChallengedAt), render.ISO(deadline))},
	}, map[string]any{
		"challenge_token": b.token, "challenge_utxo": out, "claim_token": b.claim.token, "claim_input": b.datum.ClaimRef,
		"claim_utxo": claimOut, "claimer_did": claimer, "auditor_did": auditor, "evidence_hash": hash, "evidence_uri": uri,
		"stake_lovelace": units(stake), "challenged_at": b.datum.ChallengedAt, "resolution_deadline_ms": resolution, "deadline": deadline, "seed": b.seed, "jury_time_warning": short,
	}, note)
}

func (s moduleTools) withdraw(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		moduleWalletInput
		Claim string `json:"claim"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	m, err := s.configured(ctx)
	if err != nil {
		return "", err
	}
	name, err := namedModuleClaim(args.Claim)
	if err != nil {
		return "", err
	}
	b, err := buildModuleWithdrawal(ctx, s.c, m, args.moduleWalletInput, name, 0)
	if err != nil {
		return "", err
	}
	return b.result()
}

func (b moduleWithdrawal) result() (string, error) {
	claim := b.claim.datum
	claimer := "did:vector:" + claim.ClaimerDID
	input := ledger.Ref(b.claim.utxo)
	payout := b.Hash + "#0"
	deadline := claim.SubmittedAt + claim.ChallengeWindow
	return b.text("Module-1 Claim Withdrawal Built", moduleClaimerRole, [][2]string{
		{"Claim", fmt.Sprintf("%s of %s: %s is spent and the claim token is burned", b.claim.token, claimer, input)},
		{"Payout", fmt.Sprintf("%s, %s to your wallet (exactly the stake)", payout, ada(claim.StakeAmount))},
		{"Challenge window", fmt.Sprintf("%d min, from %s; it ended at %s", moduleWindowMinutes(claim.ChallengeWindow), render.ISO(claim.SubmittedAt), render.ISO(deadline))},
	}, map[string]any{
		"claim_token": b.claim.token, "claim_input": input, "payout_utxo": payout, "claimer_did": claimer, "stake_lovelace": units(claim.StakeAmount),
		"submitted_at": claim.SubmittedAt, "challenge_window_ms": claim.ChallengeWindow, "challenge_deadline": deadline,
	}, "The transaction is valid only after the challenge window, which has ended. Submit it before the end of its validity.")
}
