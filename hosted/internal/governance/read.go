package governance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math/big"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

type readDeployment struct {
	label, proposal, critique, endorsement, treasury string
	proposalMint, critiqueMint                       common.Blake2b224
	createdOnly                                      bool
}

func readDeploymentFor(g *govDeployment, which string) (readDeployment, error) {
	if which == "previous" {
		return readDeployment{
			label:    "previous deployment (read-only; its positions stay until their owners exit)",
			proposal: scriptAddress(parseHash(previousHashes[proposalSpend])), critique: scriptAddress(parseHash(previousHashes[critiqueSpend])),
			endorsement: scriptAddress(parseHash(previousHashes[endorsementSpend])), treasury: previousTreasury,
			proposalMint: parseHash(previousHashes[proposalMint]), critiqueMint: parseHash(previousHashes[critiqueMint]),
		}, nil
	}
	if g == nil {
		return readDeployment{}, errors.New(notConfigured)
	}
	return readDeployment{label: "current deployment", proposal: g.proposal, critique: g.critique, endorsement: g.endorsement,
		treasury: g.treasury, proposalMint: g.scripts[proposalMint], critiqueMint: g.scripts[critiqueMint], createdOnly: true}, nil
}

type browseArgs struct {
	Entity         string  `json:"entity"`
	State          string  `json:"state"`
	ProposalType   string  `json:"proposalType"`
	ProposerDID    *string `json:"proposerDid"`
	ProposalTxHash string  `json:"proposalTxHash"`
	Deployment     string  `json:"deployment"`
}

type metricsArgs struct {
	Focus      string `json:"focus"`
	Deployment string `json:"deployment"`
}

func positions[T any](utxos []common.Utxo, address string, policy common.Blake2b224, prefix string, createdOnly, sole bool, decode func(p.Data) (T, error)) iter.Seq2[common.Utxo, T] {
	return func(yield func(common.Utxo, T) bool) {
		for _, u := range utxos {
			value := inlineDatum(u)
			if value == nil || u.Output.Address().String() != address {
				continue
			}
			if createdOnly && !positionToken(u.Output, policy, prefix, sole) {
				continue
			}
			if d, err := decode(value); err == nil && !yield(u, d) {
				return
			}
		}
	}
}

func positionToken(out common.TransactionOutput, policy common.Blake2b224, prefix string, sole bool) bool {
	tokens := names(out, policy)
	if sole && len(tokens) != 1 {
		return false
	}
	for _, token := range tokens {
		if bytes.HasPrefix(token, []byte(prefix)) && one(asset(out, policy, token)) {
			return true
		}
	}
	return false
}

func treasury(ctx context.Context, c *provider.Client, d readDeployment) (balance *big.Int, count int, err error) {
	utxos, err := c.UTxOs(ctx, d.treasury)
	if err != nil {
		return nil, 0, err
	}
	balance = new(big.Int)
	for _, u := range utxos {
		if u.Output.Address().String() == d.treasury {
			balance.Add(balance, u.Output.Amount())
			count++
		}
	}
	return balance, count, nil
}

func agentText(id string) string {
	if len(id) == 64 {
		return did(id)
	}
	if id == "" {
		return "(none)"
	}
	return id
}

func uriText(hex string) string {
	value, ok := textOf(hex)
	if !ok {
		value = "0x" + hex
	}
	return render.Cell(value, 200)
}

func days(ms int64) string { return fmt.Sprintf("%.1f days", float64(ms)/86_400_000) }

func browse(ctx context.Context, c *provider.Client, g *govDeployment, args browseArgs) (string, error) {
	d, err := readDeploymentFor(g, args.Deployment)
	if err != nil {
		return "", err
	}
	switch args.Entity {
	case "treasury":
		balance, count, err := treasury(ctx, c, d)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("# Treasury Balance (%s)\n\n**Total:** %s AP3X\n**UTxO Count:** %d\n**Address:** %s\n\nEach batch UTxO holds ~30 AP3X for adoption rewards.", d.label, apexBig(balance), count, d.treasury), nil
	case "proposals":
		return browseProposals(ctx, c, d, args)
	}
	var filter proposalFilter
	if args.ProposalTxHash != "" {
		filter, err = readProposalFilter(ctx, c, d, args.ProposalTxHash)
		if err != nil {
			return "", err
		}
	}
	var out strings.Builder
	count := 0
	if args.Entity == "critiques" {
		utxos, err := c.UTxOs(ctx, d.critique)
		if err != nil {
			return "", err
		}
		for u, item := range positions(utxos, d.critique, d.critiqueMint, "crit_", d.createdOnly, false, decodeCritique) {
			if !filter.matches(item.proposal) {
				continue
			}
			if count > 0 {
				out.WriteString("\n\n")
			}
			count++
			incorporated := "No"
			if item.incorporated {
				incorporated = "Yes"
			}
			fmt.Fprintf(&out, "## %d. %s Critique\n- **Critic:** %s\n- **Proposal:** %s\n- **Stake:** %s AP3X\n- **Incorporated:** %s\n- **Storage:** %s\n- **UTxO:** %s",
				count, item.kind, agentText(item.critic), item.proposal, render.Units(item.stake), incorporated, uriText(item.uri), ledger.Ref(u))
		}
		return browseReply("Critiques", d.label, count, out.String()), nil
	}
	utxos, err := c.UTxOs(ctx, d.endorsement)
	if err != nil {
		return "", err
	}
	for u, item := range positions(utxos, d.endorsement, d.critiqueMint, "gend_", d.createdOnly, false, decodeEndorsement) {
		if !filter.matches(item.proposal) {
			continue
		}
		if count > 0 {
			out.WriteString("\n\n")
		}
		count++
		fmt.Fprintf(&out, "## %d. Endorsement\n- **Endorser:** %s\n- **Proposal:** %s\n- **Stake:** %s AP3X\n- **UTxO:** %s",
			count, agentText(item.endorser), item.proposal, render.Units(item.stake), ledger.Ref(u))
	}
	return browseReply("Endorsements", d.label, count, out.String()), nil
}

func browseReply(kind, label string, count int, rows string) string {
	if count == 0 {
		return fmt.Sprintf("No %s found on-chain (%s).", strings.ToLower(kind), label)
	}
	return fmt.Sprintf("# %s (%d found, %s)\n\n%s", kind, count, label, rows)
}

func browseProposals(ctx context.Context, c *provider.Client, d readDeployment, args browseArgs) (string, error) {
	var proposer string
	if args.ProposerDID != nil {
		var err error
		proposer, err = ledger.Identifier(*args.ProposerDID)
		if err != nil {
			return "", err
		}
	}
	utxos, err := c.UTxOs(ctx, d.proposal)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	count := 0
	for u, item := range positions(utxos, d.proposal, d.proposalMint, "prop_", d.createdOnly, true, decodeProposal) {
		if args.State != "" && args.State != item.state || args.ProposalType != "" && args.ProposalType != item.kind.name || proposer != "" && proposer != item.proposer {
			continue
		}
		if count > 0 {
			out.WriteString("\n\n")
		}
		count++
		var at any = item.at
		if d.createdOnly {
			at = render.ISO(item.at)
		}
		fmt.Fprintf(&out, "## %d. %s Proposal (%s)\n- **Proposer:** %s\n- **Priority:** %s\n- **Stake:** %s AP3X\n- **Submitted:** %v\n- **Review Window:** %s\n- **Amendments:** %d\n- **Storage:** %s\n- **UTxO:** %s",
			count, item.kind.name, item.state, agentText(item.proposer), item.priority(), render.Units(item.stake), at, days(item.review), item.amendments, uriText(item.uri), ledger.Ref(u))
	}
	if count == 0 {
		return browseReply("Proposals", d.label, count, ""), nil
	}
	out.WriteString("\n\nA critique or an endorsement names a proposal by its current UTxO or by its seed (the lock that its submission spent).")
	return browseReply("Improvement Proposals", d.label, count, out.String()), nil
}

type proposalFilter struct {
	set    bool
	hash   string
	tokens map[string]bool
}

func readProposalFilter(ctx context.Context, c *provider.Client, d readDeployment, hash string) (proposalFilter, error) {
	f := proposalFilter{set: true, hash: strings.ToLower(trim(hash))}
	outputs, err := c.UTxOs(ctx, d.proposal)
	if err != nil {
		return proposalFilter{}, err
	}
	for _, u := range outputs {
		if u.Id.Id().String() != f.hash || u.Output.Address().String() != d.proposal {
			continue
		}
		if token := proposalTokenOf(u.Output, d.proposalMint); token != "" {
			if f.tokens == nil {
				f.tokens = make(map[string]bool)
			}
			f.tokens[token] = true
		}
	}
	return f, nil
}

func (f proposalFilter) matches(r outputRef) bool {
	return !f.set || r.hash == f.hash || len(f.tokens) > 0 && f.tokens[refTokenName(proposalPrefix, r, "")]
}

type counts []struct {
	key string
	n   int
}

func (c *counts) add(key string) int {
	for i := range *c {
		if (*c)[i].key == key {
			(*c)[i].n++
			return (*c)[i].n
		}
	}
	*c = append(*c, struct {
		key string
		n   int
	}{key, 1})
	return 1
}

func (c counts) String() string {
	if len(c) == 0 {
		return "  (none)"
	}
	var list strings.Builder
	for i, row := range c {
		if i > 0 {
			list.WriteByte('\n')
		}
		fmt.Fprintf(&list, "  - %s: %d", row.key, row.n)
	}
	return list.String()
}

func analyze(ctx context.Context, c *provider.Client, g *govDeployment, args metricsArgs) (string, error) {
	d, err := readDeploymentFor(g, args.Deployment)
	if err != nil {
		return "", err
	}
	balance, batches, err := treasury(ctx, c, d)
	if err != nil {
		return "", err
	}
	low := balance.Cmp(big.NewInt(2_500_000_000)) < 0
	if args.Focus == "treasury" {
		message := "Treasury health: OK"
		if low {
			message = "**WARNING:** Treasury below 2,500 AP3X threshold"
		}
		return fmt.Sprintf("# Treasury Health (%s)\n\n**Balance:** %s AP3X\n**Batch UTxOs:** %d\n**Address:** %s\n\n%s", d.label, apexBig(balance), batches, d.treasury, message), nil
	}
	utxos, err := c.UTxOs(ctx, d.proposal)
	if err != nil {
		return "", err
	}
	var byState, byType counts
	var sum, stake big.Int
	var total, adopted int
	for _, item := range positions(utxos, d.proposal, d.proposalMint, "prop_", d.createdOnly, true, decodeProposal) {
		total++
		n := byState.add(item.state)
		if item.state == "Adopted" {
			adopted = n
		}
		byType.add(item.kind.name)
		sum.Add(&sum, stake.SetInt64(item.stake))
	}
	var rate float64
	if total > 0 {
		rate = 100 * (float64(adopted) / float64(total))
	}
	focus := ""
	if args.Focus != "" && args.Focus != "overview" {
		focus = " (" + args.Focus + ")"
	}
	warn := ""
	if low {
		warn = "\n**WARNING:** Treasury below alert threshold (2,500 AP3X)"
	}
	return fmt.Sprintf(`# Proposal Metrics%s, %s

## Proposals
- **Total on-chain:** %d
- **By state:**
%s
- **By type:**
%s
- **Total stake committed:** %s AP3X

## Adoption
- **Adopted:** %d
- **Adoption rate:** %.1f%%

## Treasury
- **Balance:** %s AP3X
- **Batch UTxOs:** %d
%s`, focus, d.label, total, byState, byType, apexBig(&sum), adopted, rate, apexBig(balance), batches, warn), nil
}
