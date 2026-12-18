package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

type checkArgs struct {
	Delegation       string   `json:"delegation"`
	Action           string   `json:"action"`
	Resource         string   `json:"resource"`
	Time             *float64 `json:"time"`
	MinConfirmations float64  `json:"min_confirmations"`
}

type confirmation struct {
	Delegation    string `json:"delegation"`
	BlockHeight   *int64 `json:"block_height"`
	Confirmations *int64 `json:"confirmations"`
}

type chainConfirmations struct {
	TipHeight int64          `json:"tip_height"`
	Links     []confirmation `json:"links"`
}

func blockHeight(raw json.RawMessage) *int64 {
	var n *float64
	if json.Unmarshal(raw, &n) != nil || n == nil || *n < 0 || *n > maxSafeInt || math.Trunc(*n) != *n {
		return nil
	}
	value := int64(*n)
	return &value
}

func readConfirmations(ctx context.Context, c *provider.Client, chain []Entry) (*chainConfirmations, error) {
	var tip []json.RawMessage
	tipCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := c.KoiosGet(tipCtx, "tip", &tip)
	cancel()
	if err != nil {
		return nil, errors.New(provider.KoiosFailure("tip", err))
	}
	var first struct {
		Height json.RawMessage `json:"block_height"`
	}
	if len(tip) != 0 {
		_ = json.Unmarshal(tip[0], &first)
	}
	height := blockHeight(first.Height)
	if height == nil {
		observe.Fail(ctx)
		return nil, errors.New("Koios tip: the answer has no block height")
	}
	refs := make([]string, len(chain))
	for i, link := range chain {
		refs[i] = ledger.Ref(link.UTxO)
	}
	var rows []json.RawMessage
	infoCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const route = "utxo_info"
	if err := c.KoiosLimited(infoCtx, route, map[string]any{"_utxo_refs": refs, "_extended": true}, &rows, provider.KoiosAnswerBytes); err != nil {
		return nil, errors.New(provider.KoiosFailure(route, err))
	}
	heights := make(map[string]*int64, len(rows))
	for _, raw := range rows {
		var r struct {
			Hash   string          `json:"tx_hash"`
			Index  json.RawMessage `json:"tx_index"`
			Height json.RawMessage `json:"block_height"`
		}
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		// Match only a complete output reference. A height for another output of the mint does not confirm this link.
		if ix := blockHeight(r.Index); ix != nil {
			heights[strings.ToLower(r.Hash)+"#"+strconv.FormatInt(*ix, 10)] = blockHeight(r.Height)
		}
	}
	links := make([]confirmation, len(chain))
	for i, l := range chain {
		item := confirmation{Delegation: l.ID, BlockHeight: heights[refs[i]]}
		if item.BlockHeight != nil {
			depth := *height - *item.BlockHeight
			item.Confirmations = &depth
		}
		links[i] = item
	}
	return &chainConfirmations{TipHeight: *height, Links: links}, nil
}

func checkText(ctx context.Context, c *provider.Client, d *deployment.Deployment, a checkArgs, now int64) (string, error) {
	if !isAction(a.Action) {
		return "", errors.New("The action must follow Part 2 Section 5.1: an internal name such as marketplace.hire.v1, or an external that starts with oauth:, mcp: or https://. A pattern is not an action.")
	}
	if !isResource(a.Resource) {
		return "", errors.New("The resource must follow Part 2 Section 5.1: script: and the 56 hex characters of a script hash, or an external that starts with oauth:, mcp: or https://.")
	}
	if a.MinConfirmations < 0 || math.Trunc(a.MinConfirmations) != a.MinConfirmations {
		return "", errors.New("min_confirmations must be a whole number of at least 0")
	}
	minConf := int64(a.MinConfirmations)
	at := now
	if a.Time != nil {
		at = int64(*a.Time)
	}
	id := strings.ToLower(a.Delegation)
	session := NewReadSession(c, d)
	chain, gap, err := session.Chain(ctx, id)
	if err != nil {
		return "", err
	}
	var conf *chainConfirmations
	var problems []string
	if len(chain) == 0 {
		problems = []string{fmt.Sprintf("the delegation %s is not live: it does not exist, or it was undelegated and its token is burned", id)}
	} else {
		// The read check shows every use problem. It reads the delegator of the last visible link, even when the chain has a gap.
		records, err := session.Records(ctx, chain, true)
		if err != nil {
			return "", err
		}
		problems = UseProblems(chain, identity.ByID(records), a.Action, a.Resource, at, at)
		if minConf > 0 {
			conf, err = readConfirmations(ctx, c, chain)
			if err != nil {
				return "", err
			}
			for _, l := range conf.Links {
				if l.Confirmations == nil {
					problems = append(problems, fmt.Sprintf("Koios gives no block height for the output of the delegation %s, so its confirmations are unknown", l.Delegation))
				} else if *l.Confirmations < minConf {
					problems = append(problems, fmt.Sprintf("the delegation %s has %d confirmations, fewer than the %d that are asked for", l.Delegation, *l.Confirmations, minConf))
				}
			}
		}
	}
	usable := len(problems) == 0
	result := "not usable"
	if usable {
		result = "usable"
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Delegation Use: %s\n\nDelegation %s, action %s on resource %s, at the instant %s", result, key(id), key(render.Cell(a.Action, 120)), key(render.Cell(a.Resource, 120)), isoOrRaw(at))
	if a.Time == nil {
		md.WriteString(" (now)")
	}
	md.WriteString(".\n\n")
	if usable {
		md.WriteString("No problem found.")
	} else {
		fmt.Fprintf(&md, "%d %s:", len(problems), plural(len(problems), "problem"))
		for i, issue := range problems {
			fmt.Fprintf(&md, "\n%d. %s", i+1, render.Cell(issue, 400))
		}
	}
	ids := make([]string, len(chain))
	for i, l := range chain {
		ids[i] = l.ID
		if i == 0 {
			md.WriteString("\n\n**Chain:** ")
		} else {
			md.WriteString(" then ")
		}
		md.WriteString(key(l.ID))
	}
	if conf != nil {
		fmt.Fprintf(&md, "\n\n**Confirmations** (tip height %d): ", conf.TipHeight)
		for i, l := range conf.Links {
			if i > 0 {
				md.WriteString(", ")
			}
			md.WriteString(key(l.Delegation))
			if l.Confirmations == nil {
				md.WriteString(" unknown")
			} else {
				fmt.Fprintf(&md, " %d", *l.Confirmations)
			}
		}
	}
	md.WriteString("\n\nThe answer is for that one instant. A transaction needs its whole validity window inside the period, with each delegate Active over the whole window. The signature of the delegation key is not checked.")
	var missing any
	if gap != nil {
		missing = gap.ID
	}
	return render.WithJSON(md.String(), map[string]any{
		"delegation": id, "action": a.Action, "resource": a.Resource, "at": at, "usable": usable, "problems": problems,
		"min_confirmations": minConf, "chain": ids, "missing_parent": missing, "confirmations": conf,
	})
}
