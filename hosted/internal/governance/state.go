package governance

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

func did(id string) string { return "did:vector:" + id }

// The provider already bounds and decodes inline datum CBOR.
func inlineDatum(u common.Utxo) p.Data {
	if d := u.Output.Datum(); d != nil {
		return d.Data
	}
	return nil
}

func asset(u common.TransactionOutput, policy common.Blake2b224, name []byte) *big.Int {
	if assets := u.Assets(); assets != nil {
		return assets.Asset(policy, name)
	}
	return nil
}

func one(quantity *big.Int) bool {
	return quantity != nil && quantity.IsInt64() && quantity.Int64() == 1
}

func names(u common.TransactionOutput, policy common.Blake2b224) [][]byte {
	if assets := u.Assets(); assets != nil {
		return assets.Assets(policy)
	}
	return nil
}

func (g *govDeployment) findParams(ctx context.Context, c *provider.Client) (common.Utxo, parameters, error) {
	outputs, err := c.UTxOs(ctx, g.params)
	if err != nil {
		return common.Utxo{}, parameters{}, err
	}
	for _, u := range outputs {
		if u.Output.Address().String() != g.params || !one(asset(u.Output, g.recordPolicy, []byte(paramsRecordName))) {
			continue
		}
		if d := inlineDatum(u); d != nil {
			params, err := decodeParameters(d)
			if err != nil {
				return common.Utxo{}, parameters{}, fmt.Errorf("The GovernanceParams record %s does not decode: %w", ledger.Ref(u), err)
			}
			return u, params, nil
		}
	}
	return common.Utxo{}, parameters{}, fmt.Errorf("No GovernanceParams record at %s (GOV_PARAMS_ADDRESS): no output there holds the record token %s.params (GOV_RECORD_TOKEN_POLICY). The validators read the parameters only from this record.", g.params, g.recordPolicy)
}

func (g *govDeployment) findCrossRefs(ctx context.Context, c *provider.Client) (common.Utxo, error) {
	outputs, err := c.UTxOs(ctx, g.crossRefs)
	if err != nil {
		return common.Utxo{}, err
	}
	expected := crossRefs{g.scripts[proposalSpend].String(), g.scripts[critiqueSpend].String(), g.scripts[proposalMint].String(),
		g.scripts[critiqueMint].String(), g.scripts[endorsementSpend].String()}
	for _, u := range outputs {
		if u.Output.Address().String() != g.crossRefs || len(names(u.Output, g.refsPolicy)) == 0 {
			continue
		}
		if d := inlineDatum(u); d != nil {
			if refs, err := decodeCrossRefs(d); err == nil && refs == expected {
				return u, nil
			}
		}
	}
	return common.Utxo{}, fmt.Errorf("No CrossRefs output of this deployment at %s (GOV_CROSSREFS_ADDRESS): no output with a %s token names proposal_spend %s, critique_spend %s, proposal_mint %s, critique_mint %s and endorsement_spend %s (the 5-field GovernanceCrossRefs).",
		g.crossRefs, g.refsPolicy, expected[0], expected[1], expected[2], expected[3], expected[4])
}

type activityEntry struct {
	u common.Utxo
	d activityDatum
}

type activityList struct {
	head  *activityEntry
	nodes map[string]*activityEntry
}

func (g *govDeployment) activityFrom(outputs []common.Utxo) (activityList, error) {
	list := activityList{nodes: make(map[string]*activityEntry)}
	policy := g.scripts[proposalMint]
	for _, u := range outputs {
		if u.Output.Address().String() != g.proposal {
			continue
		}
		head := asset(u.Output, g.recordPolicy, []byte(activityRecordName))
		atHead := head != nil && head.Sign() > 0
		tokens := names(u.Output, policy)
		if !atHead && !hasPrefix(tokens, "pact_") {
			continue
		}
		value := inlineDatum(u)
		if value == nil {
			return activityList{}, fmt.Errorf("The activity list entry %s has no inline datum.", ledger.Ref(u))
		}
		d, err := decodeActivity(value)
		if err != nil {
			return activityList{}, fmt.Errorf("The activity list entry %s does not decode: %w", ledger.Ref(u), err)
		}
		if atHead {
			if !one(head) || len(tokens) != 0 || d.agent != "" {
				return activityList{}, fmt.Errorf("%s holds the activity record token but is not a valid head of the activity list.", ledger.Ref(u))
			}
			if list.head != nil {
				return activityList{}, errors.New("Several outputs hold the activity record token.")
			}
			list.head = &activityEntry{u, d}
			continue
		}
		if d.agent == "" || len(tokens) != 1 || hex.EncodeToString(tokens[0]) != activityTokenName(d.agent) || !one(asset(u.Output, policy, tokens[0])) {
			return activityList{}, fmt.Errorf("%s holds an activity token but is not the node of its agent.", ledger.Ref(u))
		}
		if list.nodes[d.agent] != nil {
			return activityList{}, fmt.Errorf("%s has several nodes in the activity list.", did(d.agent))
		}
		list.nodes[d.agent] = &activityEntry{u, d}
	}
	if list.head == nil {
		return activityList{}, fmt.Errorf("No head of the activity list at %s: no output there holds the record token %s.activity, which the record step of the Module-6 deployment creates.", g.proposal, g.recordPolicy)
	}
	count := 0
	for prev, next := list.head.d.agent, list.head.d.next; next != ""; {
		node := list.nodes[next]
		if node == nil {
			return activityList{}, fmt.Errorf("The activity list names %s, which has no node.", did(next))
		}
		if next <= prev || count >= len(list.nodes) {
			return activityList{}, errors.New("The activity list is not in ascending order.")
		}
		count++
		prev, next = next, node.d.next
	}
	if count != len(list.nodes) {
		return activityList{}, errors.New("Some activity nodes are not in the list that starts at the head.")
	}
	return list, nil
}

func (g *govDeployment) activity(ctx context.Context, c *provider.Client) (activityList, error) {
	outputs, err := c.UTxOs(ctx, g.proposal)
	if err != nil {
		return activityList{}, err
	}
	return g.activityFrom(outputs)
}

func (l activityList) predecessor(id string) (*activityEntry, error) {
	if l.nodes[id] != nil {
		return nil, fmt.Errorf("%s already has a node in the activity list; its next submission spends that node.", did(id))
	}
	for entry := l.head; entry != nil && entry.d.agent < id; entry = l.nodes[entry.d.next] {
		if entry.d.next == "" || id < entry.d.next {
			return entry, nil
		}
	}
	return nil, fmt.Errorf("The activity list has no predecessor for %s.", did(id))
}

func hasPrefix(names [][]byte, prefix string) bool {
	for _, name := range names {
		if bytes.HasPrefix(name, []byte(prefix)) {
			return true
		}
	}
	return false
}

func proposalTokenOf(o common.TransactionOutput, policy common.Blake2b224) string {
	tokens := names(o, policy)
	if len(tokens) == 1 && bytes.HasPrefix(tokens[0], []byte("prop_")) && one(asset(o, policy, tokens[0])) {
		return hex.EncodeToString(tokens[0])
	}
	return ""
}

type proposalTarget struct {
	seed outputRef
	u    common.Utxo
	d    proposalDatum
}

func targetFrom(seed outputRef, u common.Utxo) (proposalTarget, error) {
	value := inlineDatum(u)
	if value == nil {
		return proposalTarget{}, fmt.Errorf("The proposal %s has no inline datum.", ledger.Ref(u))
	}
	d, err := decodeProposal(value)
	if err != nil {
		return proposalTarget{}, fmt.Errorf("The proposal %s does not decode: %w", ledger.Ref(u), err)
	}
	return proposalTarget{seed, u, d}, nil
}

// resolveProposal accepts a seed or, at lock time, the current proposal
// output. A critique or endorsement datum always names the seed.
func (g *govDeployment) resolveProposal(ctx context.Context, c *provider.Client, ref outputRef, seedOnly bool) (proposalTarget, error) {
	outputs, err := c.UTxOs(ctx, g.proposal)
	if err != nil {
		return proposalTarget{}, err
	}
	name, _ := hex.DecodeString(refTokenName(proposalPrefix, ref, ""))
	var current *common.Utxo
	for i := range outputs {
		u := &outputs[i]
		if u.Output.Address().String() != g.proposal {
			continue
		}
		if one(asset(u.Output, g.scripts[proposalMint], name)) {
			return targetFrom(ref, *u)
		}
		if !seedOnly && int64(u.Id.Index()) == ref.index && u.Id.Id().String() == ref.hash {
			current = u
		}
	}
	if seedOnly {
		return proposalTarget{}, fmt.Errorf("No proposal at %s holds the proposal token of the seed %s: the proposal has ended, or the seed names no proposal of this deployment.", g.proposal, ref)
	}
	if current == nil {
		return proposalTarget{}, fmt.Errorf("%s is neither a proposal of this Module-6 deployment nor the seed of one: no output at %s is %s, and none holds the proposal token of that seed.", ref, g.proposal, ref)
	}
	token := proposalTokenOf(current.Output, g.scripts[proposalMint])
	if token == "" {
		return proposalTarget{}, fmt.Errorf("%s holds no proposal token: it is a proposal lock whose submission (step 2) has not happened, not a submitted proposal.", ref)
	}
	seed, err := findSeed(ctx, c, ref, g.scripts[proposalSpend].String(), token)
	if err != nil {
		return proposalTarget{}, err
	}
	return targetFrom(seed, *current)
}

const maxSeedSteps = 32

func findSeed(ctx context.Context, c *provider.Client, ref outputRef, spendHash, token string) (outputRef, error) {
	seen := map[string]bool{ref.hash: true}
	frontier := []string{ref.hash}
	for range maxSeedSteps {
		if len(frontier) == 0 {
			break
		}
		inputs, err := koiosInputs(ctx, c, frontier, spendHash)
		if err != nil {
			return outputRef{}, fmt.Errorf("Could not find the seed of the proposal %s: %w. Name the proposal by its seed instead.", ref, err)
		}
		for _, hash := range frontier {
			if _, ok := inputs[hash]; !ok {
				return outputRef{}, fmt.Errorf("Koios does not know the transaction %s yet, so the seed of the proposal %s cannot be found; retry later or name the proposal by its seed.", hash, ref)
			}
		}
		var next []string
		checked := make(map[outputRef]bool)
		for _, hash := range frontier {
			for _, in := range inputs[hash] {
				if checked[in] {
					continue
				}
				checked[in] = true
				if refTokenName(proposalPrefix, in, "") == token {
					return in, nil
				}
				if !seen[in.hash] {
					seen[in.hash] = true
					next = append(next, in.hash)
				}
			}
		}
		frontier = next
	}
	return outputRef{}, fmt.Errorf("Could not find the seed of the proposal %s within %d transactions; name the proposal by its seed instead.", ref, maxSeedSteps)
}

func koiosInputs(ctx context.Context, c *provider.Client, hashes []string, atCredential string) (map[string][]outputRef, error) {
	var rows []struct {
		Hash   string `json:"tx_hash"`
		Inputs []struct {
			Hash    string   `json:"tx_hash"`
			Index   *float64 `json:"tx_index"`
			Payment struct {
				Credential string `json:"cred"`
			} `json:"payment_addr"`
		} `json:"inputs"`
	}
	if err := c.Koios(ctx, "tx_info", map[string]any{"_tx_hashes": hashes, "_inputs": true, "_assets": true}, &rows); err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		wanted[hash] = true
	}
	out := make(map[string][]outputRef, len(rows))
	for _, row := range rows {
		hash := strings.ToLower(row.Hash)
		if !wanted[hash] {
			continue
		}
		if len(row.Inputs) == 0 {
			return nil, errors.New("Koios tx_info: response has no inputs")
		}
		var refs []outputRef
		for _, in := range row.Inputs {
			if !strings.EqualFold(in.Payment.Credential, atCredential) || !validHex(in.Hash, 32) || !safeWhole(in.Index) || *in.Index < 0 {
				continue
			}
			refs = append(refs, outputRef{strings.ToLower(in.Hash), int64(*in.Index)})
		}
		out[hash] = refs
	}
	return out, nil
}
