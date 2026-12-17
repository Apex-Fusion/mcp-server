package delegation

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const maxDepth = identity.MaxDepth

// ErrNotLive means the requested delegation token has no current output on the node.
var ErrNotLive = errors.New("delegation is not live")

// ReadRefusal distinguishes a local chain or datum refusal from a failed provider request.
type ReadRefusal struct {
	Reason string
	cause  error
}

func (e *ReadRefusal) Error() string { return e.Reason }
func (e *ReadRefusal) Unwrap() error { return e.cause }

// Gap names the missing parent. Reason names the missing parent and the last live child.
type Gap struct{ ID, Reason string }

// Find returns an authenticated live delegation, or nil if the node does not hold it.
func Find(ctx context.Context, c *provider.Client, d *deployment.Deployment, id string) (*Entry, error) {
	if d == nil {
		return nil, errors.New(deployment.NotConfigured)
	}
	id = strings.ToLower(id)
	if !fixedHex(id, 32) {
		return nil, &ReadRefusal{Reason: fmt.Sprintf("%s is not an identifier (64 lowercase hex characters).", jsonQuote(id))}
	}
	u, err := ledger.FindToken(ctx, c, d.DelegationAddress, d.DelegationHash, id)
	if err != nil || u == nil {
		return nil, err
	}
	inline := u.Output.Datum()
	if inline == nil {
		return nil, &ReadRefusal{Reason: fmt.Sprintf("The delegation %s (%s) has no inline datum.", id, ledger.Ref(*u))}
	}
	v, err := decodeData(inline.Data)
	if err != nil {
		return nil, &ReadRefusal{Reason: fmt.Sprintf("The delegation %s (%s) does not decode: %s", id, ledger.Ref(*u), err), cause: err}
	}
	return &Entry{ID: id, UTxO: *u, Delegation: v}, nil
}

type lookup[T any] struct {
	entry *T
	err   error
}

// ReadSession keeps one lookup per link and record during one tool call. The caller owns its time budget.
type ReadSession struct {
	client     *provider.Client
	deployment *deployment.Deployment
	links      map[string]lookup[Entry]
	records    map[string]lookup[identity.Entry]
}

func NewReadSession(c *provider.Client, d *deployment.Deployment) *ReadSession {
	return &ReadSession{client: c, deployment: d}
}

func (s *ReadSession) findLink(ctx context.Context, id string) (*Entry, error) {
	if existing, ok := s.links[id]; ok {
		return existing.entry, existing.err
	}
	link, err := Find(ctx, s.client, s.deployment, id)
	if s.links == nil {
		s.links = make(map[string]lookup[Entry])
	}
	s.links[id] = lookup[Entry]{link, err}
	return link, err
}

// Chain returns the leaf first and any parents up to a root or the first missing parent.
// A missing leaf is an empty chain, not a gap. Cycles cannot complete within the depth limit.
func (s *ReadSession) Chain(ctx context.Context, id string) ([]Entry, *Gap, error) {
	var chain []Entry
	for next := strings.ToLower(id); ; {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(chain) == maxDepth {
			return nil, nil, &ReadRefusal{Reason: "The delegation chain is longer than 4 links."}
		}
		link, err := s.findLink(ctx, next)
		if err != nil {
			return nil, nil, err
		}
		if link == nil {
			if len(chain) == 0 {
				return nil, nil, nil
			}
			child := chain[len(chain)-1].ID
			return chain, &Gap{ID: next, Reason: fmt.Sprintf("The parent delegation %s of %s no longer exists (undelegated), so the chain cannot be used.", next, child)}, nil
		}
		chain = append(chain, *link)
		next = link.Delegation.Parent
		if next == "" {
			return chain, nil, nil
		}
	}
}

// ChainToGap is the chain lookup for builders, which require a live leaf.
func ChainToGap(ctx context.Context, c *provider.Client, d *deployment.Deployment, id string) ([]Entry, *Gap, error) {
	chain, gap, err := NewReadSession(c, d).Chain(ctx, id)
	if err == nil && len(chain) == 0 {
		err = &ReadRefusal{Reason: fmt.Sprintf("No live delegation %s: it does not exist or has been undelegated.", strings.ToLower(id)), cause: ErrNotLive}
	}
	return chain, gap, err
}

func (s *ReadSession) record(ctx context.Context, id, what string) (identity.Entry, error) {
	result, ok := s.records[id]
	if !ok {
		if s.records == nil {
			s.records = make(map[string]lookup[identity.Entry])
		}
		result.entry, result.err = identity.Find(ctx, s.client, s.deployment, id)
		s.records[id] = result
	}
	if result.err != nil {
		var refusal *identity.ReadRefusal
		if errors.As(result.err, &refusal) {
			return identity.Entry{}, &ReadRefusal{Reason: refusal.Error(), cause: refusal}
		}
		return identity.Entry{}, result.err
	}
	if result.entry == nil {
		return identity.Entry{}, &ReadRefusal{Reason: fmt.Sprintf("No %s for %s in the identity registry: the identifier is not registered (or the record is not confirmed yet).", what, did(id))}
	}
	return *result.entry, nil
}

// Records reads each delegate, the root delegator when it is an agent, and their identity ancestors.
// A chain that ends at a gap has no root delegator.
func (s *ReadSession) Records(ctx context.Context, chain []Entry, endsAtRoot bool) ([]identity.Entry, error) {
	if len(chain) == 0 {
		return nil, nil
	}
	var entries []identity.Entry
	seen := make(map[string]bool)
	add := func(id, what string) error {
		for range maxDepth + 1 {
			if err := ctx.Err(); err != nil {
				return err
			}
			current, err := s.record(ctx, id, what)
			if err != nil {
				return err
			}
			if !seen[current.ID] {
				seen[current.ID] = true
				entries = append(entries, current)
			}
			if current.Record.Lineage.Type != "Subagent" {
				return nil
			}
			id, what = current.Record.Lineage.Parent, "parent record"
		}
		return &ReadRefusal{Reason: "The lineage is deeper than 4 levels."}
	}
	for _, link := range chain {
		if err := add(link.Delegation.Delegate, "record of the delegate"); err != nil {
			return nil, err
		}
	}
	root := chain[len(chain)-1].Delegation.Delegator
	if endsAtRoot && root.Type == agent {
		if err := add(root.ID, "record of the delegator"); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func ChainRecords(ctx context.Context, c *provider.Client, d *deployment.Deployment, chain []Entry, endsAtRoot bool) ([]identity.Entry, error) {
	return NewReadSession(c, d).Records(ctx, chain, endsAtRoot)
}

// liveKeys scans the script address on the node. Koios can lag a recent mint or burn.
// Only keys listed by the delegate can be relevant to this build.
func liveKeys(ctx context.Context, c *provider.Client, d *deployment.Deployment, keys []string) (map[string]string, error) {
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(d.DelegationHash)); err != nil {
		return nil, err
	}
	us, err := c.UTxOs(ctx, d.DelegationAddress)
	if err != nil {
		return nil, err
	}
	used := make(map[string]string)
	for _, u := range us {
		a := u.Output.Assets()
		inline := u.Output.Datum()
		if a == nil || inline == nil || u.Output.Address().String() != d.DelegationAddress {
			continue
		}
		names := a.Assets(policy)
		if len(names) != 1 {
			continue
		}
		q := a.Asset(policy, names[0])
		if q == nil || !q.IsInt64() || q.Int64() != 1 {
			continue
		}
		datum, err := parseDatum(inline.Data)
		if err != nil {
			continue // An undecodable output is not a live delegation.
		}
		if _, found := used[datum.DelegateKey]; !found && slices.Contains(keys, datum.DelegateKey) {
			used[datum.DelegateKey] = hex.EncodeToString(names[0])
		}
	}
	return used, nil
}
