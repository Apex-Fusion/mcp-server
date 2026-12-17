package governance

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	positionDeposit = 2_000_000
	activityDeposit = 2_000_000
	standardReview  = 7 * 86_400_000
)

var governableParams = map[string]struct{}{
	"MIN_CLAIM_STAKE": {}, "MIN_CHALLENGE_WINDOW": {}, "JURY_SIZE": {}, "JURY_FEE_RATE": {}, "MIN_SELF_STAKE": {}, "MIN_ENDORSEMENT": {}, "DECAY_RATE": {},
	"MAX_ENDORSEMENT_MULTIPLIER": {}, "MIN_PROPOSAL_STAKE": {}, "MIN_CRITIQUE_STAKE": {}, "MIN_GOVERNANCE_ENDORSEMENT": {}, "MIN_REVIEW_WINDOW": {},
	"MAX_REVIEW_WINDOW": {}, "MAX_AMENDMENTS": {}, "MAX_ACTIVE_PROPOSALS": {}, "COOLDOWN_BETWEEN_PROPOSALS": {}, "PROPOSER_REWARD_SHARE": {},
	"CRITIC_REWARD_SHARE": {}, "PROTOCOL_FEE_RATE": {}, "MIN_ADOPTION_REWARD": {}, "MAX_ADOPTION_REWARD": {}, "MAX_INCORPORATED_CRITIQUES": {},
	"MAX_TREASURY_REQUEST": {}, "EMERGENCY_STAKE_MULTIPLIER": {}, "EMERGENCY_REVIEW_WINDOW": {}, "TREASURY_BATCH_SIZE": {}, "MIN_TREASURY_BATCHES": {},
	"ADOPTION_REWARD_BASE": {}, "GAME_ACTIVATION": {},
}

type typeParams struct {
	ParamName            string   `json:"paramName"`
	Current              *float64 `json:"currentValue"`
	Proposed             *float64 `json:"proposedValue"`
	Amount               *float64 `json:"amount"`
	RecipientDescription string   `json:"recipientDescription"`
	UpgradeHash          string   `json:"upgradeHash"`
	GameID               *float64 `json:"gameId"`
}

func safeWhole(n *float64) bool {
	return n != nil && math.Abs(*n) <= maxSafeInteger && math.Trunc(*n) == *n
}

func typeFrom(name string, input typeParams) (proposalType, error) {
	t := proposalType{name: name}
	switch name {
	case "ParameterChange":
		if input.ParamName == "" || !safeWhole(input.Current) || !safeWhole(input.Proposed) {
			return t, errors.New("ParameterChange requires paramName, currentValue, proposedValue (whole numbers).")
		}
		t.text, t.amount, t.proposed = utf8Hex(input.ParamName), big.NewInt(int64(*input.Current)), big.NewInt(int64(*input.Proposed))
	case "TreasurySpend":
		if !safeWhole(input.Amount) || input.RecipientDescription == "" {
			return t, errors.New("TreasurySpend requires amount (lovelace, a whole number), recipientDescription.")
		}
		t.text, t.amount = utf8Hex(input.RecipientDescription), big.NewInt(int64(*input.Amount))
	case "ProtocolUpgrade":
		if !validHex(input.UpgradeHash, 32) {
			return t, errors.New("ProtocolUpgrade requires upgradeHash: the blake2b-256 hash of the upgrade description, 64 hex characters.")
		}
		t.text = strings.ToLower(input.UpgradeHash)
	case "GameActivation":
		if !safeWhole(input.GameID) {
			return t, errors.New("GameActivation requires gameId, a positive whole number.")
		}
		t.amount = big.NewInt(int64(*input.GameID))
	case "GeneralSuggestion":
	default:
		return t, errors.New("Unknown proposal type.")
	}
	return t, nil
}

func stakeLovelace(amount float64, minimum int64, kind string) (int64, error) {
	if !(amount >= float64(minimum)) {
		return 0, fmt.Errorf("%s stake must be at least %d AP3X.", kind, minimum)
	}
	if math.IsInf(amount, 0) || amount >= 1e21 {
		return 0, fmt.Errorf("Amount is out of range: %g", amount)
	}
	text := strconv.FormatFloat(amount, 'f', -1, 64)
	whole, frac, _ := strings.Cut(text, ".")
	if len(frac) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", text)
	}
	n, err := strconv.ParseInt(whole+frac+strings.Repeat("0", 6-len(frac)), 10, 64)
	if err != nil || n > math.MaxInt64-positionDeposit {
		return 0, fmt.Errorf("Amount is out of range: %s", text)
	}
	return n, nil
}

func apexBig(n *big.Int) string {
	if n.IsInt64() && n.Sign() >= 0 {
		return render.Units(n.Int64())
	}
	var whole, fraction big.Int
	whole.QuoRem(n, big.NewInt(1_000_000), &fraction)
	if n.Sign() < 0 && whole.Sign() == 0 {
		return fmt.Sprintf("-0.%06d", fraction.Abs(&fraction).Int64())
	}
	return fmt.Sprintf("%s.%06d", &whole, fraction.Abs(&fraction).Int64())
}

func proposalTypeProblem(t proposalType, params parameters) string {
	switch t.name {
	case "ParameterChange":
		name, ok := textOf(t.text)
		if !ok {
			name = t.text
		}
		if _, found := governableParams[name]; !ok || !found {
			return fmt.Sprintf("%q is not a governable parameter", name)
		}
	case "TreasurySpend":
		if t.amount.Sign() <= 0 || t.amount.Cmp(params[maxTreasury]) > 0 {
			return fmt.Sprintf("the treasury amount must be more than 0 and at most %s lovelace", params[maxTreasury])
		}
	case "ProtocolUpgrade":
		if len(t.text) != 64 {
			return "the upgrade description hash is not 32 bytes"
		}
	case "GameActivation":
		if t.amount.Sign() <= 0 {
			return "the game id must be positive"
		}
	}
	return ""
}

func proposalProblems(d proposalDatum, params parameters, documentPending bool) []string {
	var problems []string
	if len(d.hash) != 64 {
		problems = append(problems, "proposal_hash is not 32 bytes")
	}
	if d.uri == "" && !documentPending {
		problems = append(problems, "storage_uri is empty")
	}
	if problem := proposalTypeProblem(d.kind, params); problem != "" {
		problems = append(problems, problem)
	}
	stake, review := big.NewInt(d.stake), big.NewInt(d.review)
	if d.emergency {
		if d.kind.name != "ParameterChange" && d.kind.name != "ProtocolUpgrade" {
			problems = append(problems, "an Emergency proposal must be a ParameterChange or a ProtocolUpgrade")
		}
		var emergencyStake big.Int
		emergencyStake.Quo(emergencyStake.Mul(params[minProposalStake], params[emergencyFactor]), big.NewInt(1000))
		if stake.Cmp(&emergencyStake) < 0 {
			problems = append(problems, fmt.Sprintf("the stake of an Emergency proposal is below the minimum of %s AP3X", apexBig(&emergencyStake)))
		}
		if review.Cmp(params[emergencyWindow]) != 0 {
			problems = append(problems, fmt.Sprintf("the review window of an Emergency proposal must be %s ms", params[emergencyWindow]))
		}
	} else {
		if stake.Cmp(params[minProposalStake]) < 0 {
			problems = append(problems, fmt.Sprintf("the stake is below the minimum of %s AP3X", apexBig(params[minProposalStake])))
		}
		if review.Cmp(params[minReviewWindow]) < 0 || review.Cmp(params[maxReviewWindow]) > 0 {
			problems = append(problems, fmt.Sprintf("the review window must be from %s to %s ms", params[minReviewWindow], params[maxReviewWindow]))
		}
	}
	if d.state != "Open" {
		problems = append(problems, "a new proposal must be Open")
	}
	if d.amendments != 0 || len(d.incorporated) != 0 {
		problems = append(problems, "a new proposal has no amendments and no incorporated critiques")
	}
	return problems
}

func rateProblem(node *activityEntry, params parameters, lo int64) string {
	if node == nil {
		return ""
	}
	d := node.d
	if big.NewInt(d.count).Cmp(params[maxActive]) >= 0 {
		return fmt.Sprintf("%s has %d active proposals; the limit is %s", did(d.agent), d.count, params[maxActive])
	}
	var allowed big.Int
	allowed.Add(big.NewInt(d.last), params[proposalCooldown])
	if big.NewInt(lo).Cmp(&allowed) < 0 {
		allowedText := allowed.String() + " POSIX ms"
		if allowed.IsInt64() && allowed.Int64() <= maxTime {
			allowedText = render.ISO(allowed.Int64())
		}
		return fmt.Sprintf("the proposal cooldown of %s ends at %s; the validity window starts at %s", did(d.agent), allowedText, render.ISO(lo))
	}
	return ""
}

func targetProblems(proposal proposalDatum, stake int64, minimum *big.Int) []string {
	var problems []string
	if proposal.state != "Open" && proposal.state != "Amended" {
		problems = append(problems, fmt.Sprintf("the proposal is %s, not Open or Amended", proposal.state))
	}
	if big.NewInt(stake).Cmp(minimum) < 0 {
		problems = append(problems, fmt.Sprintf("the stake is below the minimum of %s AP3X", apexBig(minimum)))
	}
	return problems
}

func critiqueProblems(d critiqueDatum, proposal proposalDatum, params parameters) []string {
	problems := targetProblems(proposal, d.stake, params[minCritiqueStake])
	if len(d.hash) != 64 {
		problems = append(problems, "critique_hash is not 32 bytes")
	}
	if d.incorporated {
		problems = append(problems, "a new critique is not incorporated")
	}
	if d.critic == proposal.proposer && d.kind != "Amendment" {
		problems = append(problems, "the proposer can only write an Amendment critique of its own proposal")
	}
	return problems
}

func endorsementProblems(d endorsementDatum, proposal proposalDatum, params parameters) []string {
	problems := targetProblems(proposal, d.stake, params[minEndorsement])
	if d.endorser == proposal.proposer {
		problems = append(problems, "an agent cannot endorse its own proposal")
	}
	return problems
}

func distinctPartyProblems(problems []string, id string, record identity.Record, key credential, proposal proposalDatum, proposer identity.Record) []string {
	if id == proposal.proposer {
		problems = append(problems, "the agent is the proposer")
	}
	if record.Controller == proposer.Controller {
		problems = append(problems, "the agent and the proposer have the same controller key")
	}
	if key == proposal.credential {
		problems = append(problems, "the credential of the agent is the proposer credential")
	}
	if record.Lineage.Type == "Subagent" && record.Lineage.Parent == proposal.proposer {
		problems = append(problems, "the agent is a subagent of the proposer")
	}
	if proposer.Lineage.Type == "Subagent" && proposer.Lineage.Parent == id {
		problems = append(problems, "the proposer is a subagent of the agent")
	}
	if record.Lineage.Type == "Subagent" && proposer.Lineage.Type == "Subagent" && record.Lineage.Parent == proposer.Lineage.Parent {
		problems = append(problems, "the agent and the proposer are subagents of the same parent")
	}
	return problems
}

func refuse(what string, problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("The %s does not meet the contract rules: %s.", what, strings.Join(problems, "; "))
}
