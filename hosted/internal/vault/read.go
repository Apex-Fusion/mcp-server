package vault

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	readBudget  = 30 * time.Second
	defaultPage = 20
	maxPage     = 50
	notOnNode   = "the node does not hold this output: it is spent, or the indexer is ahead"
)

var errReadBudget = errors.New("The call ran for 30 s and stopped: the node or Koios answers too slowly, or the read needs too many requests. Retry in a minute. A list can ask for fewer rows (limit).")

type getArgs struct {
	VaultRef   string `json:"vault_ref"`
	Owner      string `json:"owner_key_hash"`
	Delegation string `json:"delegation"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
}

type output struct {
	ref, address string
	lovelace     int64
	vault        datum
	utxo         common.Utxo // Present only for an output confirmed on the node.
}

func atVault(addr common.Address, hash string) bool {
	return addr.PaymentAddress() != nil && addr.Type()&common.AddressTypeScriptBit != 0 && addr.PaymentKeyHash().String() == hash
}

func readVault(ctx context.Context, c *provider.Client, d *deployment.Deployment, rawRef string) (output, error) {
	ref, err := canonicalRef(rawRef)
	if err != nil {
		return output{}, localRefusal(err.Error())
	}
	rows, err := c.ByRef(ctx, []string{ref})
	if err != nil {
		return output{}, err
	}
	if len(rows) != 1 || ledger.Ref(rows[0]) != ref {
		return output{}, localRefusal(fmt.Sprintf("Vault %s is not an unspent output on the node: it has been spent or closed, or it is not confirmed yet.", ref))
	}
	u := rows[0]
	addr := u.Output.Address()
	if !atVault(addr, d.VaultHash) {
		return output{}, localRefusal(fmt.Sprintf("UTxO %s is not at the vault address.", ref))
	}
	data := u.Output.Datum()
	if data == nil {
		return output{}, localRefusal(fmt.Sprintf("Vault %s has no inline datum.", ref))
	}
	v, err := datumOf(data.Data)
	if err != nil {
		return output{}, localRefusal(fmt.Sprintf("Vault %s does not hold a vault datum: %s", ref, err))
	}
	amount := u.Output.Amount()
	if !amount.IsInt64() {
		return output{}, fmt.Errorf("Vault %s holds lovelace above the supported range.", ref)
	}
	return output{ref: ref, address: addr.String(), lovelace: amount.Int64(), vault: v, utxo: u}, nil
}

type allowance struct {
	end       int64
	running   bool
	remaining *big.Int
	nextMax   int64
}

func periodAllowance(v datum, limit delegation.ValueLimit, lo, room int64) allowance {
	end := v.periodStart + limit.PeriodMS
	running := lo < end
	remaining := big.NewInt(limit.Total)
	if running {
		remaining.Sub(remaining, v.spent)
		if remaining.Sign() < 0 {
			remaining.SetInt64(0)
		}
	}
	nextMax := min(room, limit.PerTx)
	if remaining.IsInt64() {
		nextMax = min(nextMax, remaining.Int64())
	}
	return allowance{end: end, running: running, remaining: remaining, nextMax: nextMax}
}

type smallestEscrow struct {
	minimum, buildFloor int64
}

func escrowMinimum(chain *ledger.Chain, d *deployment.Deployment, owner delegation.Delegator, delegateKey string, lo, hi int64) (smallestEscrow, error) {
	const fiveByteAmount = 0xffff_ffff
	const deliverByBufferMS = 180_000
	zeroHash := strings.Repeat("0", 64)
	refund, err := (datum{kind: returnedKind, owner: owner}).encode()
	if err != nil {
		return smallestEscrow{}, err
	}
	advert := marketplace.Advert{Supplier: zeroHash[:56], AgentID: zeroHash, Price: fiveByteAmount}
	raw, err := marketplace.IdentityEscrowDatum(advert, zeroHash+"#0", delegateKey, zeroHash, zeroHash, lo+60_000, hi+deliverByBufferMS, d.VaultAddress, refund)
	if err != nil {
		return smallestEscrow{}, err
	}
	payment, err := inlinePayment(d.EscrowAddress, raw)
	if err != nil {
		return smallestEscrow{}, err
	}
	if err := payment.EnsureMinUTXO(chain); err != nil {
		return smallestEscrow{}, err
	}
	floor, err := marketplace.EscrowLockFloor(raw, 0)
	if err != nil {
		return smallestEscrow{}, err
	}
	return smallestEscrow{minimum: payment.Lovelace, buildFloor: floor}, nil
}

type liveReading struct {
	delegationLive   bool
	missingParent    string
	err              error
	limit            *delegation.ValueLimit
	ownerIsDelegator *bool
	problems         []string
	allowance        *allowance
	escrow           *smallestEscrow
}

type reading struct {
	output output
	onNode bool
	live   *liveReading
}

type vaultPage struct {
	items                []reading
	total, offset, limit int
	byDelegator          bool
}

func getVault(ctx context.Context, c *provider.Client, d *deployment.Deployment, a getArgs, now int64) (string, error) {
	count := 0
	for _, value := range [...]string{a.VaultRef, a.Owner, a.Delegation} {
		if value != "" {
			count++
		}
	}
	if count != 1 {
		return "", errors.New("Give exactly one of vault_ref, owner_key_hash and delegation.")
	}
	if d == nil {
		return "", errors.New(deployment.NotConfigured)
	}
	if a.Limit == 0 {
		a.Limit = defaultPage
	}
	if a.Offset < 0 {
		return "", errors.New("offset must be a whole number of at least 0")
	}
	if a.Limit < 1 || a.Limit > maxPage {
		return "", fmt.Errorf("limit must be a whole number from 1 to %d", maxPage)
	}
	a.Owner, a.Delegation = strings.ToLower(a.Owner), strings.ToLower(a.Delegation)
	ctx, cancel := context.WithTimeoutCause(ctx, readBudget, errReadBudget)
	defer cancel()
	page, err := readVaults(ctx, c, d, a, now)
	if errors.Is(context.Cause(ctx), errReadBudget) {
		return "", errReadBudget
	}
	if err != nil {
		return "", err
	}
	return pageText(a, page, now)
}

func readVaults(ctx context.Context, c *provider.Client, d *deployment.Deployment, a getArgs, now int64) (vaultPage, error) {
	page := vaultPage{offset: a.Offset, limit: a.Limit, byDelegator: true}
	var outputs []output
	var owners map[string]delegation.Delegator
	session := delegation.NewReadSession(c, d)
	switch {
	case a.VaultRef != "":
		out, err := readVault(ctx, c, d, a.VaultRef)
		if err != nil {
			return vaultPage{}, err
		}
		outputs = []output{out}
	case a.Owner != "":
		if !isHex(a.Owner, 28) {
			return vaultPage{}, errors.New("The owner key hash must be 56 hex characters.")
		}
		var err error
		outputs, err = listedVaults(ctx, c, d, a.Owner, "Give the delegation to narrow the read.", func(v datum) bool {
			return v.owner.Type == "PrincipalKey" && v.owner.Hash == a.Owner
		})
		if err != nil {
			return vaultPage{}, err
		}
		if slices.ContainsFunc(outputs, func(o output) bool { return o.vault.kind == liveKind }) {
			owners, err = listedDelegators(ctx, c, d)
			if err != nil {
				var tooMany *tooManyMatches
				if !errors.As(err, &tooMany) {
					return vaultPage{}, err
				}
				page.byDelegator = false
			}
		}
	default:
		if !isHex(a.Delegation, 32) {
			return vaultPage{}, errors.New("The delegation must be 64 hex characters.")
		}
		var err error
		outputs, err = listedVaults(ctx, c, d, a.Delegation, "Give the owner key hash to narrow the read.", func(v datum) bool {
			return v.kind == liveKind && v.delegation == a.Delegation
		})
		if err != nil {
			return vaultPage{}, err
		}
		if len(outputs) != 0 {
			links, _, err := session.Chain(ctx, a.Delegation)
			if err != nil {
				if ctx.Err() != nil {
					return vaultPage{}, ctx.Err()
				}
				page.byDelegator = false
			} else if len(links) > 0 {
				owners = map[string]delegation.Delegator{a.Delegation: links[0].Delegation.Delegator}
			}
		}
	}
	sortVaults(outputs, owners)
	page.total = len(outputs)
	start := min(a.Offset, len(outputs))
	shown := outputs[start:min(len(outputs), start+a.Limit)]
	page.items = make([]reading, 0, len(shown))
	var held map[string]common.Utxo
	if a.VaultRef == "" && len(shown) != 0 {
		refs := make([]string, len(shown))
		for i, o := range shown {
			refs[i] = o.ref
		}
		rows, err := c.ByRef(ctx, refs)
		if err != nil {
			return vaultPage{}, err
		}
		held = make(map[string]common.Utxo, len(rows))
		for _, u := range rows {
			if atVault(u.Output.Address(), d.VaultHash) {
				held[ledger.Ref(u)] = u
			}
		}
	}
	lo, hi, err := ledger.WindowAt(now, 1)
	if err != nil {
		return vaultPage{}, err
	}
	var params *ledger.Chain
	for _, o := range shown {
		if err := ctx.Err(); err != nil {
			return vaultPage{}, err
		}
		if held != nil {
			u, ok := held[o.ref]
			if !ok {
				r := reading{output: o}
				if o.vault.kind == liveKind {
					r.live = &liveReading{problems: []string{notOnNode}}
				}
				page.items = append(page.items, r)
				continue
			}
			amount := u.Output.Amount()
			if !amount.IsInt64() {
				return vaultPage{}, fmt.Errorf("Vault %s holds lovelace above the supported range.", o.ref)
			}
			o.utxo, o.address, o.lovelace = u, u.Output.Address().String(), amount.Int64()
		}
		r := reading{output: o, onNode: true}
		if o.vault.kind == liveKind {
			live, err := readLive(ctx, c, d, o, session, lo, hi, &params)
			if err != nil {
				return vaultPage{}, err
			}
			r.live = live
		}
		page.items = append(page.items, r)
	}
	return page, nil
}

func sortVaults(rows []output, owners map[string]delegation.Delegator) {
	rank := func(o output) int {
		if o.vault.kind == returnedKind {
			return 2
		}
		if owner, ok := owners[o.vault.delegation]; ok && sameOwner(owner, o.vault.owner) {
			return 0
		}
		return 1
	}
	slices.SortFunc(rows, func(a, b output) int {
		ra, rb := rank(a), rank(b)
		if ra != rb {
			return cmp.Compare(ra, rb)
		}
		if ra == 0 && a.lovelace != b.lovelace {
			return cmp.Compare(b.lovelace, a.lovelace)
		}
		return cmp.Compare(a.ref, b.ref)
	})
}

func readLive(ctx context.Context, c *provider.Client, d *deployment.Deployment, out output, session *delegation.ReadSession, lo, hi int64, params **ledger.Chain) (*liveReading, error) {
	v := out.vault
	r := &liveReading{problems: []string{}}
	links, gap, err := session.Chain(ctx, v.delegation)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.err = err
		return r, nil
	}
	if out.utxo.Output.Assets() != nil {
		r.problems = append(r.problems, "the output holds assets other than AP3X, so it cannot pay (the vault contract refuses a Pay from it); its owner can close it")
	}
	if len(links) == 0 {
		r.problems = append(r.problems, fmt.Sprintf("the delegation %s does not exist: it was never made, or it was undelegated and its token is burned; the owner can still close this output", v.delegation))
		return r, nil
	}
	r.delegationLive = true
	if gap != nil {
		r.missingParent = gap.ID
	}
	leaf := links[0].Delegation
	r.limit = leaf.Value
	same := sameOwner(leaf.Delegator, v.owner)
	r.ownerIsDelegator = &same
	if !same {
		r.problems = append(r.problems, "the owner of this output is not the delegator of the delegation, so it cannot pay (Part 2 Section 5.3)")
	}
	if r.limit == nil {
		r.problems = append(r.problems, "the delegation has no value limit, and a vault pays only under one (Part 2 Section 5.3)")
	}
	// The read checks the records of the existing links, including the last
	// link's delegator. The use checks report a missing ancestor separately.
	records, err := session.Records(ctx, links, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.problems = append(r.problems, "the records that the use checks read cannot be read ("+err.Error()+")")
	} else {
		problems := delegation.UseProblems(links, identity.ByID(records), delegation.HireAction, delegation.EscrowResource(d.EscrowHash), lo, hi)
		r.problems = append(r.problems, problems...)
	}
	if len(r.problems) != 0 {
		return r, nil
	}
	if *params == nil {
		p, err := c.Parameters(ctx)
		if err != nil {
			return nil, err
		}
		*params = &ledger.Chain{Params: p}
	}
	// Use the largest continuing datum that a permitted payment can write.
	next := v
	next.spent, next.periodStart = big.NewInt(r.limit.Total), max(v.periodStart, hi)
	raw, err := next.encode()
	if err != nil {
		return nil, err
	}
	payment, err := inlinePayment(d.VaultAddress, raw)
	if err != nil {
		return nil, err
	}
	if err := payment.EnsureMinUTXO(*params); err != nil {
		return nil, err
	}
	escrow, err := escrowMinimum(*params, d, v.owner, leaf.DelegateKey, lo, hi)
	if err != nil {
		return nil, err
	}
	r.escrow = &escrow
	kept := payment.Lovelace
	room := max(out.lovelace-kept, 0)
	a := periodAllowance(v, *r.limit, lo, room)
	needs := fmt.Sprintf("and the smallest escrow output needs %d lovelace (its ledger minimum): no payment can leave this output", escrow.minimum)
	if room < escrow.minimum {
		r.problems = append(r.problems, fmt.Sprintf("the vault holds %d lovelace and its next output needs %d, so a payment may lock at most %d, %s", out.lovelace, kept, room, needs))
	}
	if a.remaining.Cmp(big.NewInt(escrow.minimum)) < 0 {
		r.problems = append(r.problems, fmt.Sprintf("the delegation allows %s more lovelace in the period that a payment built now falls in, %s", a.remaining, needs))
	}
	if r.limit.PerTx < escrow.minimum {
		r.problems = append(r.problems, fmt.Sprintf("the delegation allows %d lovelace for one payment, %s", r.limit.PerTx, needs))
	}
	if len(r.problems) == 0 {
		r.allowance = &a
	}
	return r, nil
}
