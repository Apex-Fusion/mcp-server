package delegation

import (
	"context"
	"encoding/json"
	"errors"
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

const (
	profileTip = "vector_get_agent_profile { agent_id } shows a record, its controller and its keys with their purposes"
	fundsTip   = "The wallet needs about 2 AP3X for the fee and the delegation output, and one pure AP3X output of at least 5 AP3X as collateral"
	readTip    = "The server needs the identity deployment values (VECTOR_IDENTITY_*) and a node and Koios that it can reach"
	retryTip   = "The node or Koios may be unreachable; retry in a minute"
)

func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_build_delegation_delegate"] = handler(d, "build delegation", []string{
		profileTip, "The delegate key must be listed with the delegation purpose in the delegate record and unused by other live delegations; one agent holds at most one live delegation per listed key", fundsTip,
	}, func(ctx context.Context, a delegateArgs) (string, error) {
		return buildDelegate(ctx, c, d, a, time.Now().UnixMilli())
	})
	tools["vector_build_delegation_undelegate"] = handler(d, "build undelegation", []string{profileTip, fundsTip}, func(ctx context.Context, a undelegateArgs) (string, error) {
		return buildUndelegate(ctx, c, d, a, time.Now().UnixMilli())
	})
	tools["vector_get_delegation"] = handler(d, "read the delegation", []string{readTip, retryTip}, limitedRead(func(ctx context.Context, a getArgs) (string, error) {
		return getText(ctx, NewReadSession(c, d), strings.ToLower(a.Delegation))
	}))
	tools["vector_check_delegation_use"] = handler(d, "check the delegation use", []string{readTip, retryTip, "For a vault payment the action is " + HireAction + " and the resource is script:<escrow script hash>"}, limitedRead(func(ctx context.Context, a checkArgs) (string, error) {
		return checkText(ctx, c, d, a, time.Now().UnixMilli())
	}))
}

func handler[A any](d *deployment.Deployment, action string, tips []string, run func(context.Context, A) (string, error)) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		if d == nil {
			return render.Failure(action, errors.New(deployment.NotConfigured), tips...), nil
		}
		var a A
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", err
		}
		text, err := run(ctx, a)
		if err != nil {
			return render.Failure(action, err, tips...), nil
		}
		return text, nil
	}
}

var readExpired = errors.New("The call ran for 30 s and stopped: the node or Koios answers too slowly, or the read needs too many requests. Retry in a minute. A list can ask for fewer rows (limit).")

func limitedRead[A any](run func(context.Context, A) (string, error)) func(context.Context, A) (string, error) {
	return func(ctx context.Context, a A) (string, error) {
		ctx, cancel := context.WithTimeoutCause(ctx, 30*time.Second, readExpired)
		defer cancel()
		text, err := run(ctx, a)
		if context.Cause(ctx) == readExpired {
			return "", readExpired
		}
		return text, err
	}
}

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ada(n int64) string  { return render.Units(n) + " AP3X" }
func key(s string) string { return "`" + s + "`" }

func limitText(v *ValueLimit) string {
	if v == nil {
		return "none"
	}
	return fmt.Sprintf("%s per payment, %s per period of %d ms", ada(v.PerTx), ada(v.Total), v.PeriodMS)
}

func patternCells(hexes []string) []string {
	ps := PatternsOf(hexes)
	for i, s := range ps {
		ps[i] = render.Cell(s, 120)
	}
	return ps
}

func delegateText(address, id, seed string, d Datum, index int, deposit int64, b ledger.Build, lo, hi int64, signers ledger.Signers) (string, error) {
	who := did(d.Delegator.ID)
	delegator := map[string]any{"agent_did": who}
	if d.Delegator.Type == principalKey {
		who = "principal key " + d.Delegator.Hash
		delegator = map[string]any{"principal_key_hash": d.Delegator.Hash, "organisation": nil}
		if h := d.Delegator.Organisation; h != nil {
			shown, ok := decodedText(*h)
			if ok {
				delegator["organisation"] = shown
			} else {
				shown = *h
			}
			who += " for " + render.Cell(shown, 64)
		}
	}
	chain := "root delegation (depth 1)"
	if d.Parent != "" {
		chain = fmt.Sprintf("sub-delegation of %s (depth %d)", d.Parent, d.Depth)
	}
	actions, resources := PatternsOf(d.Actions), PatternsOf(d.Resources)
	shownResources := "none (covers no resource)"
	if len(resources) != 0 {
		shownResources = strings.Join(patternCells(d.Resources), ", ")
	}
	facts := [][2]string{
		{"Delegation", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again for a new identifier)", id, seed)},
		{"Delegator", who}, {"Delegate", did(d.Delegate) + ", delegate key " + d.DelegateKey}, {"Chain", chain},
		{"Actions", strings.Join(patternCells(d.Actions), ", ")}, {"Resources", shownResources},
		{"Period", isoOrRaw(d.NotBefore) + " to " + isoOrRaw(d.NotAfter)}, {"Further levels", strconv.FormatInt(d.Remaining, 10)},
	}
	if d.Value != nil {
		facts = append(facts, [2]string{"Value limit", limitText(d.Value)})
	}
	if d.Purpose != "" {
		facts = append(facts, [2]string{"Purpose", d.Purpose})
	}
	facts = append(facts, [2]string{"Delegation output", fmt.Sprintf("#%d at %s, %s (the ledger minimum; undelegate returns it)", index, address, ada(deposit))})
	return render.BuildText("Delegation Built", facts, b, lo, hi, signers, map[string]any{
		"delegation": id, "seed": seed, "delegator": delegator, "delegate_did": did(d.Delegate), "delegate_key_hash": d.DelegateKey,
		"parent": optional(d.Parent), "depth": d.Depth, "remaining": d.Remaining, "actions": actions, "resources": resources,
		"not_before": d.NotBefore, "not_after": d.NotAfter, "value_limit": valueJSON(d.Value, "per_tx_lovelace", "total_lovelace"),
		"purpose": optional(d.Purpose), "delegation_output_index": index, "delegation_lovelace": strconv.FormatInt(deposit, 10),
	}, "")
}

func undelegateText(target *Entry, authority string, level int, b ledger.Build, lo, hi int64, signers ledger.Signers) (string, error) {
	who := render.Cell(authority, 200)
	if level > 0 {
		who += fmt.Sprintf(" (an ancestor %d %s up)", level, plural(level, "level"))
	}
	deposit := target.UTxO.Output.Amount()
	facts := [][2]string{
		{"Delegation", target.ID}, {"Delegate", did(target.Delegation.Delegate) + ", delegate key " + target.Delegation.DelegateKey},
		{"Signed by", who}, {"Released", ada(deposit.Int64()) + " return to the wallet (less the fee)"},
		{"Effect", "the delegation and every delegation below it become unusable at once"},
	}
	return render.BuildText("Undelegation Built", facts, b, lo, hi, signers, map[string]any{
		"delegation": target.ID, "action": "Undelegate", "authority": authority, "authority_link": level, "released_lovelace": deposit.String(),
	}, "")
}

func plural(n int, one string) string {
	if n == 1 {
		return one
	}
	return one + "s"
}

// DelegatorJSON renders the public identity and the organisation bytes with the ledger-read limits.
func DelegatorJSON(d Delegator) map[string]any {
	if d.Type == agent {
		return map[string]any{"type": agent, "agent_did": did(d.ID), "agent": d.ID}
	}
	out := map[string]any{"type": principalKey, "key_hash": d.Hash, "organisation": nil, "organisation_hex": nil, "organisation_bytes": nil}
	if d.Organisation != nil {
		length := len(*d.Organisation) / 2
		out["organisation_bytes"] = length
		if length <= 64 {
			out["organisation_hex"] = *d.Organisation
			if text, ok := decodedText(*d.Organisation); ok {
				out["organisation"] = render.Cell(text, 64)
			}
		}
	}
	return out
}

// DelegatorText is plain ledger-read text. The caller flattens it for its surrounding markdown.
func DelegatorText(d Delegator) string {
	if d.Type == agent {
		return "agent " + did(d.ID)
	}
	who := "principal key " + d.Hash
	if d.Organisation == nil {
		return who
	}
	h := *d.Organisation
	if length := len(h) / 2; length > 64 {
		return fmt.Sprintf("%s (an organisation of %d bytes, not shown)", who, length)
	}
	shown, ok := decodedText(h)
	if !ok {
		shown = "0x" + h
	}
	return who + " (organisation " + render.Cell(shown, 64) + ")"
}

func linkJSON(l Entry) map[string]any {
	d := l.Delegation
	return map[string]any{
		"delegation": l.ID, "output_ref": ledger.Ref(l.UTxO), "lovelace": l.UTxO.Output.Amount().String(),
		"delegator": DelegatorJSON(d.Delegator), "parent": optional(d.Parent), "delegate": d.Delegate, "delegate_did": did(d.Delegate), "delegate_key": d.DelegateKey,
		"actions": patternCells(d.Actions), "actions_hex": d.Actions, "resources": patternCells(d.Resources), "resources_hex": d.Resources,
		"not_before": d.NotBefore, "not_after": d.NotAfter, "depth": d.Depth, "remaining": d.Remaining,
		"purpose": optional(d.Purpose), "value": valueJSON(d.Value, "per_tx", "total"),
	}
}

func patternList(hexes []string) string {
	if len(hexes) == 0 {
		return "none (an empty list covers nothing)"
	}
	shown := patternCells(hexes)
	for i, s := range shown {
		shown[i] = key(s)
	}
	return strings.Join(shown, ", ")
}

func linkFacts(md *strings.Builder, l Entry) {
	d := l.Delegation
	purpose := "none"
	if d.Purpose != "" {
		purpose = key(d.Purpose)
	}
	facts := [...][2]string{
		{"Output", fmt.Sprintf("%s at the delegation address, %s", key(ledger.Ref(l.UTxO)), ada(l.UTxO.Output.Amount().Int64()))},
		{"Delegator", render.Cell(DelegatorText(d.Delegator), 200)},
		{"Delegate", did(d.Delegate) + ", delegation key " + key(d.DelegateKey)},
		{"Actions", patternList(d.Actions)}, {"Resources", patternList(d.Resources)}, {"Period", isoOrRaw(d.NotBefore) + " to " + isoOrRaw(d.NotAfter)},
		{"Depth", fmt.Sprintf("%d, %d further %s allowed below it", d.Depth, d.Remaining, plural(int(d.Remaining), "hop"))},
		{"Purpose", purpose}, {"Value limit", limitText(d.Value)},
	}
	for i, fact := range facts {
		if i > 0 {
			md.WriteByte('\n')
		}
		fmt.Fprintf(md, "**%s:** %s", fact[0], fact[1])
	}
}

type getArgs struct {
	Delegation string `json:"delegation"`
}

func getText(ctx context.Context, s *ReadSession, id string) (string, error) {
	chain, gap, err := s.Chain(ctx, id)
	if err != nil {
		return "", err
	}
	details := make([]map[string]any, len(chain))
	var missing any
	if gap != nil {
		missing = gap.ID
	}
	extra := map[string]any{"delegation": id, "live": len(chain) > 0, "missing_parent": missing, "chain": details}
	if len(chain) == 0 {
		return render.WithJSON(fmt.Sprintf("# Delegation Not Live\n\nNo output at the delegation address holds the delegation token %s. The delegation does not exist, or it was undelegated and its token is burned.", id), extra)
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Delegation %s\n\n", key(chain[0].ID))
	linkFacts(&md, chain[0])
	fmt.Fprintf(&md, "\n\n**Chain to the root:** %d %s", len(chain), plural(len(chain), "link"))
	if gap == nil && len(chain) == 1 {
		md.WriteString(" (this delegation is the root)")
	}
	for i, l := range chain {
		details[i] = linkJSON(l)
		if i > 0 {
			fmt.Fprintf(&md, "\n\n### Parent %d: %s\n\n", i, key(l.ID))
			linkFacts(&md, l)
		}
	}
	if gap != nil {
		fmt.Fprintf(&md, "\n\nThe parent delegation %s does not exist: it was undelegated. This delegation, and every delegation below it, cannot be used.", key(gap.ID))
	}
	return render.WithJSON(md.String(), extra)
}
