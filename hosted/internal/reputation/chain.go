package reputation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

// Vector mainnet Module-3 identity deployment. The parameters and cross
// references can move; their tokens authenticate the new outputs.
const (
	vectorStartMS     = 1_756_485_600_000
	identityPolicy    = "d958b823faaa76977d0a07bd9622e87d8e2c85f6692f7f8e8db77762"
	scriptRef         = "0add1592bdf312fede7f66c48835dee17638af884d37e7246b2bab7e01752ae0#0"
	paramsAddress     = "addr1wxaeuer7d65hgafupdsl7gesmnm6yacsa92v53strt4jf3guqevxp"
	paramsPolicy      = "8295dad015ecba3d5f7b346083d0c879794ab065b1c7ec1a533f2657"
	paramsName        = "706172616d73"
	refsPolicy        = "78d0c5547001110c61bcafb143d1c332b7427d91b9ce3f9dbb8d364a"
	refsName          = "72657075746174696f6e5f72656673"
	endorsementPolicy = "21ac1502ba7bab74e98ef3ad256bba1622a1351934ac19d0432126fe"
)

func agentID(did string) (string, error) {
	value := strings.TrimSpace(did)
	if legacy, ok := strings.CutPrefix(value, "did:vector:agent:"); ok {
		policy, id, ok := strings.Cut(legacy, ":")
		if ok && lowerHex(policy, 28) && lowerHex(id, 32) {
			return "", fmt.Errorf("%s is a DID of the legacy registry. The stake tools take an identity DID, did:vector:<64 lowercase hex>. Adopt the agent into the identity registry first; its identity DID is then did:vector:%s.", render.Cell(value, 160), id)
		}
	}
	id := strings.TrimPrefix(value, "did:vector:")
	if !lowerHex(id, 32) {
		return "", fmt.Errorf("%s is not an identity DID: expected did:vector:<64 lowercase hex>.", render.Cell(value, 160))
	}
	return id, nil
}

func assertRegistry(d *deployment.Deployment) error {
	if d.IdentityHash != identityPolicy {
		return fmt.Errorf("This server's identity registry (policy %s) is not the registry that the Module-3 reputation validator reads (policy %s): the validator would not find the agent's record. Nothing was built.", d.IdentityHash, identityPolicy)
	}
	return nil
}

var nodeFailurePattern = regexp.MustCompile(`^Ogmios request failed \([\w/]+\): (?:network error|invalid response|the node gave no list|-?\d+|error)`)

func nodeFailure(err error) string {
	if msg := nodeFailurePattern.FindString(err.Error()); msg != "" {
		return msg
	}
	return "node request failed (network error or timeout)"
}

func assertVectorMainnet(ctx context.Context, c *provider.Client) (int64, error) {
	start, err := c.SystemStart(ctx)
	if err != nil {
		observe.Fail(ctx)
		if strings.HasSuffix(err.Error(), ": invalid system start time") {
			return 0, errors.New("The node did not report a usable chain start time (got NaN), so the slot clock was not set.")
		}
		return 0, fmt.Errorf("Could not read the chain clock from the node: %s", nodeFailure(err))
	}
	if start != vectorStartMS {
		return 0, fmt.Errorf("The node reports a chain start of %s, not Vector mainnet's %s. The Module-3 reputation deployment is on Vector mainnet only; nothing was built.", isoOrRaw(start), isoOrRaw(vectorStartMS))
	}
	return start, nil
}

type stakeParams struct {
	minimum, cooldown int64
}

type moduleRefs struct {
	script, params, cross common.Utxo
	stakeParams
}

func readModuleReferences(ctx context.Context, c *provider.Client) (moduleRefs, error) {
	var result moduleRefs
	scripts, err := c.ByRef(ctx, []string{scriptRef})
	if err != nil {
		observe.Fail(ctx)
		return result, fmt.Errorf("Could not read the reputation module's reference script from the node: %s", nodeFailure(err))
	}
	if len(scripts) != 1 || ledger.Ref(scripts[0]) != scriptRef {
		return result, fmt.Errorf("The reputation module's reference script %s is not on the ledger. This server pins that output by its reference, so it needs a new release when the module publishes the script again. Nothing was built.", scriptRef)
	}
	script := scripts[0].Output.ScriptRef()
	if script == nil || script.Hash() != policyHash {
		return result, fmt.Errorf("The output %s does not carry the reputation validator; nothing was built.", scriptRef)
	}
	result.script = scripts[0]
	byToken := func(policy, name, what string) (common.Utxo, error) {
		out, err := ledger.FindToken(ctx, c, paramsAddress, policy, name)
		if err != nil {
			observe.Fail(ctx)
			return common.Utxo{}, fmt.Errorf("Could not read the reputation module's %s from the node: %s", what, nodeFailure(err))
		}
		if out == nil {
			return common.Utxo{}, fmt.Errorf("The node lists no output at the params holder %s that holds the token %s%s, the record token of the reputation module's %s. Nothing was built.", paramsAddress, policy, name, what)
		}
		return *out, nil
	}
	result.params, err = byToken(paramsPolicy, paramsName, "parameters")
	if err != nil {
		return result, err
	}
	datum := result.params.Output.Datum()
	if datum == nil {
		return result, fmt.Errorf("The parameters output %s has no inline datum; nothing was built.", ledger.Ref(result.params))
	}
	result.stakeParams, err = decodeStakeParams(datum.Data)
	if err != nil {
		return result, fmt.Errorf("The module's parameters at %s could not be read (%s); nothing was built.", ledger.Ref(result.params), err)
	}
	result.cross, err = byToken(refsPolicy, refsName, "cross-validator references")
	if err != nil {
		return result, err
	}
	if !crossRefsMatch(result.cross.Output.Datum()) {
		return result, fmt.Errorf("The cross-validator references at %s do not name this deployment's reputation and endorsement validators; nothing was built.", ledger.Ref(result.cross))
	}
	return result, nil
}

func decodeStakeParams(datum p.Data) (stakeParams, error) {
	f, err := p.Fields(datum, 0, 22)
	if err != nil {
		return stakeParams{}, errors.New("not the module parameters datum (expected constructor 0 with 22 fields)")
	}
	min, minErr := p.Number(f[0])
	cooldown, delayErr := p.Number(f[3])
	if minErr != nil || delayErr != nil || min <= 0 || cooldown < 0 {
		return stakeParams{}, errors.New("module parameters: min_self_stake must be a positive integer and stake_cooldown a whole number")
	}
	return stakeParams{minimum: min, cooldown: cooldown}, nil
}

func crossRefsMatch(datum *common.Datum) bool {
	if datum == nil {
		return false
	}
	fields, err := p.Fields(datum.Data, 0, 2)
	if err != nil {
		return false
	}
	rep, _ := p.Hex(fields[0], 28)
	endorsement, _ := p.Hex(fields[1], 28)
	return rep == reputationPolicy && endorsement == endorsementPolicy
}

type stakeOutput struct {
	utxo  common.Utxo
	datum stakeDatum
	ref   string
}

type agentFunds struct {
	stakes, openings []stakeOutput
}

func agentOutputs(ctx context.Context, c *provider.Client, id string, includeOpenings bool) (agentFunds, error) {
	utxos, err := c.UTxOs(ctx, reputationAddress)
	if err != nil {
		return agentFunds{}, fmt.Errorf("Could not read the reputation address from the node: %s", nodeFailure(err))
	}
	var held agentFunds
	name := tokenName(id)
	for _, u := range utxos {
		if u.Output.Address().String() != reputationAddress {
			continue
		}
		assets, datum := u.Output.Assets(), u.Output.Datum()
		var hasStakeToken bool
		if assets != nil {
			qty := assets.Asset(policyHash, name)
			hasStakeToken = qty != nil && qty.Sign() > 0
		}
		if hasStakeToken {
			ref := ledger.Ref(u)
			if datum == nil {
				return agentFunds{}, fmt.Errorf("The stake output %s of the agent has no inline datum; nothing was built.", ref)
			}
			stake, err := stakeDatumOf(datum.Data)
			if err != nil {
				return agentFunds{}, fmt.Errorf("The stake output %s of the agent does not decode (%s); nothing was built.", ref, err)
			}
			held.stakes = append(held.stakes, stakeOutput{u, stake, ref})
		} else if includeOpenings && assets == nil && datum != nil {
			if opening, err := stakeDatumOf(datum.Data); err == nil && opening.agent == id {
				held.openings = append(held.openings, stakeOutput{u, opening, ledger.Ref(u)})
			}
		}
	}
	return held, nil
}

func parseRef(raw string) (string, error) {
	hash, index, ok := strings.Cut(strings.TrimSpace(raw), "#")
	hash = strings.ToLower(hash)
	n, err := strconv.ParseUint(index, 10, 32)
	if !ok || err != nil || !lowerHex(hash, 32) {
		return "", fmt.Errorf("Invalid out ref %q: expected <64-hex txid>#<index>", raw)
	}
	return hash + "#" + strconv.FormatUint(n, 10), nil
}

func readOpening(ctx context.Context, c *provider.Client, openingRef string) (stakeOutput, error) {
	ref, err := parseRef(openingRef)
	if err != nil {
		return stakeOutput{}, err
	}
	outputs, err := c.ByRef(ctx, []string{ref})
	if err != nil {
		return stakeOutput{}, fmt.Errorf("Could not read the opening output %s from the node: %s", ref, nodeFailure(err))
	}
	if len(outputs) != 1 || ledger.Ref(outputs[0]) != ref {
		return stakeOutput{}, fmt.Errorf("The node does not list %s as unspent: the step 1 transaction has not confirmed yet (run vector_await_transaction first), or the output was already consumed.", ref)
	}
	u := outputs[0]
	if u.Output.Address().String() != reputationAddress {
		return stakeOutput{}, fmt.Errorf("%s is not at the reputation address; pass the opening_ref that vector_build_reputation_stake_open returned.", ref)
	}
	if u.Output.Assets() != nil {
		return stakeOutput{}, fmt.Errorf("%s holds tokens, so it is a stake or a bonus of the module, not an opening output.", ref)
	}
	datum := u.Output.Datum()
	if datum == nil {
		return stakeOutput{}, fmt.Errorf("%s has no inline datum, so it is not an opening output.", ref)
	}
	stake, err := stakeDatumOf(datum.Data)
	if err != nil {
		return stakeOutput{}, fmt.Errorf("%s is not an opening output (%s).", ref, err)
	}
	return stakeOutput{u, stake, ref}, nil
}

func pickStake(stakes []stakeOutput, did string, selected *string) (stakeOutput, error) {
	if selected != nil {
		ref, err := parseRef(*selected)
		if err != nil {
			return stakeOutput{}, err
		}
		for _, stake := range stakes {
			if stake.ref == ref {
				return stake, nil
			}
		}
		detail := ", which has no stake"
		if len(stakes) > 0 {
			detail = "; its stakes: " + strings.Join(outputRefs(stakes), ", ")
		}
		return stakeOutput{}, fmt.Errorf("%s is not a stake of %s%s.", ref, did, detail)
	}
	switch len(stakes) {
	case 0:
		return stakeOutput{}, fmt.Errorf("%s has no stake on the Module-3 reputation deployment. Make one with vector_build_reputation_stake_open and vector_build_reputation_stake.", did)
	case 1:
		return stakes[0], nil
	default:
		return stakeOutput{}, fmt.Errorf("%s has %d stakes (%s); name the one to use in stake_ref.", did, len(stakes), strings.Join(outputRefs(stakes), ", "))
	}
}

func outputRefs(outputs []stakeOutput) []string {
	refs := make([]string, len(outputs))
	for i, out := range outputs {
		refs[i] = out.ref
	}
	return refs
}
