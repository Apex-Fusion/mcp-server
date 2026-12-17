// Package cosign requests a delegate's witness without holding a signing key.
package cosign

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	cosignPath       = "/cosign/delegate"
	maxResponseBytes = 65_536
	callTimeout      = 30 * time.Second
	maxRangeMS       = 3_600_000
)

var shownOrigin = regexp.MustCompile(`^https://[a-z0-9.-]+(:[0-9]+)?$`)

type sendRequest func(context.Context, string, string, http.Header, []byte, int64, time.Duration) (int, []byte, error)

type service struct {
	node        *provider.Client
	deployment  *deployment.Deployment
	send        sendRequest
	now         func() time.Time
	limiter     *originLimiter
	systemStart atomic.Pointer[int64]
}

// Register adds vector_delegation_request_cosign to the hosted tool inventory.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	s := &service{node: c, deployment: d, send: outbound.Do, now: time.Now, limiter: sharedLimiter}
	tools["vector_delegation_request_cosign"] = s.handle
}

func (s *service) handle(ctx context.Context, raw json.RawMessage) (string, error) {
	if s.deployment == nil {
		return failure(errors.New(deployment.NotConfigured)), nil
	}
	var input struct {
		TxCBOR string `json:"txCbor"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", err
	}
	return s.request(ctx, input.TxCBOR, server.Identity(ctx))
}

type prepared struct {
	*delegateTx
	origin string
	lo, hi int64
	wallet []string
}

func (s *service) prepare(ctx context.Context, txHex string, now int64) (prepared, error) {
	t, err := readDelegate(txHex, s.deployment)
	if err != nil {
		return prepared{}, err
	}
	key := t.grant.DelegateKey
	if t.counts[key] != 0 {
		return prepared{}, fmt.Errorf("The transaction already carries a signature of the delegate key %s: there is nothing to request. Sign it with the other required keys and submit it.", key)
	}
	if err := t.checkDelegator(); err != nil {
		return prepared{}, err
	}
	lo, hi, err := s.window(ctx, t, now)
	if err != nil {
		return prepared{}, err
	}
	id := t.grant.Delegate
	records, err := identity.WithAncestors(ctx, s.node, s.deployment, id, "record of the delegate")
	if err != nil {
		return prepared{}, err
	}
	r := records[0].Record
	status, err := identity.Effective(r, identity.ByID(records), lo, hi)
	if err != nil {
		return prepared{}, err
	}
	if status != "Active" {
		return prepared{}, fmt.Errorf("The delegate %s is %s over the validity window of the transaction; it must be Active (Part 2 Section 5.2), so the ledger refuses the transaction.", did(id), status)
	}
	if !identity.ActiveKey(r, key, identity.PurposeDelegation) {
		listed := make([]string, 0, len(r.Keys))
		for _, k := range r.Keys {
			if identity.KeyHasPurpose(k, identity.PurposeDelegation) {
				listed = append(listed, identity.KeyHash(k.Key))
			}
		}
		keys := "none"
		if len(listed) != 0 {
			keys = strings.Join(listed, ", ")
		}
		return prepared{}, fmt.Errorf("The record of the delegate %s does not list the delegate key %s with the delegation purpose (active_key, Part 2 Section 5.2), so the ledger refuses the transaction. Its delegation keys: %s.", did(id), key, keys)
	}
	origin, err := agentOrigin(r, id)
	if err != nil {
		return prepared{}, err
	}
	wallet, err := walletKeys(ctx, s.node, t)
	if err != nil {
		return prepared{}, err
	}
	return prepared{delegateTx: t, origin: origin, lo: lo, hi: hi, wallet: wallet}, nil
}

func (s *service) window(ctx context.Context, t *delegateTx, now int64) (int64, int64, error) {
	const needed = 1<<3 | 1<<8 // ttl and validity interval start
	if t.wire.body.keys&needed != needed {
		return 0, 0, errors.New("The transaction has no finite validity window: it needs a start and an end (Part 2 Section 3.2), so the ledger refuses it.")
	}
	start := s.systemStart.Load()
	if start == nil {
		ms, err := s.node.SystemStart(ctx)
		if err != nil {
			return 0, 0, fmt.Errorf("Could not read the chain clock from the node: %w", err)
		}
		if ms%1000 != 0 {
			return 0, 0, fmt.Errorf("The chain's slot zero time (%d ms) is not a whole number of seconds, so the validity window cannot be placed on slot boundaries; nothing was built.", ms)
		}
		s.systemStart.CompareAndSwap(nil, &ms)
		start = s.systemStart.Load()
	}
	// Bound slot arithmetic before multiplication. The caller's result uses
	// milliseconds that JSON clients can represent without rounding.
	const maxSafeMS = 1<<53 - 1
	maxSlot := uint64((maxSafeMS - *start) / 1000)
	if t.start > maxSlot || t.end > maxSlot {
		return 0, 0, errors.New("The validity window of the transaction is outside the supported POSIX time range.")
	}
	lo, hi := *start+int64(t.start)*1000, *start+int64(t.end)*1000
	if hi <= lo {
		return 0, 0, fmt.Errorf("The validity window of the transaction is empty: it starts at %s and ends at %s.", isoOrRaw(lo), isoOrRaw(hi))
	}
	if hi-lo > maxRangeMS {
		return 0, 0, fmt.Errorf("The validity window of the transaction is %d minutes long, and the delegation contract accepts at most %d (Part 2 Section 3.2).", (hi-lo+30_000)/60_000, maxRangeMS/60_000)
	}
	if now >= hi {
		return 0, 0, fmt.Errorf("The validity window of the transaction ended at %s. Build the transaction again.", isoOrRaw(hi))
	}
	return lo, hi, nil
}

func utf8Text(h string) (string, bool) {
	raw, err := hex.DecodeString(h)
	if err != nil || !utf8.Valid(raw) {
		return "", false
	}
	return strings.TrimPrefix(string(raw), "\ufeff"), true
}

func agentOrigin(r identity.Record, id string) (string, error) {
	whose := "record of the delegate " + did(id)
	text, ok := utf8Text(r.Endpoint)
	if !ok {
		return "", fmt.Errorf("The %s has an endpoint that is not text (its bytes are not UTF-8).", whose)
	}
	if trim(text) == "" {
		if r.Lineage.Type == "Subagent" {
			return "", fmt.Errorf("The delegate %s is a subagent, and a subagent record has no endpoint by rule (Part 2 Section 3.3), so there is no agent to ask. The holder of the delegate key of the subagent can sign the delegation, or the delegation can name an agent that has an endpoint.", did(id))
		}
		return "", fmt.Errorf("The %s has no endpoint, so there is no agent to ask.", whose)
	}
	u, err := outbound.SafeURL(text)
	switch {
	case err == nil, errors.Is(err, outbound.ErrPrivateAddress):
		// Keep the normalized origin for the quota check. Do will refuse a
		// private address without opening a connection.
		return u.Scheme + "://" + u.Host, nil
	case errors.Is(err, outbound.ErrScheme):
		return "", fmt.Errorf("The %s has an endpoint that is not an https URL: the tool sends only to https endpoints.", whose)
	case errors.Is(err, outbound.ErrCredentials):
		return "", fmt.Errorf("The endpoint in the %s carries a user name or password, so the tool sends nothing to it.", whose)
	default:
		return "", fmt.Errorf("The %s has an endpoint that is not a URL.", whose)
	}
}

func walletKeys(ctx context.Context, c *provider.Client, t *delegateTx) ([]string, error) {
	utxos, err := c.ByRef(ctx, t.refs)
	if err != nil {
		return nil, fmt.Errorf("Could not read the inputs of the transaction from the node: %w", err)
	}
	present := make(map[string]struct{}, len(utxos))
	keys := make([]string, 0, len(utxos))
	for _, u := range utxos {
		ref := ledger.Ref(u)
		present[ref] = struct{}{}
		if t.refRoles[ref]&(spend|collateral) != 0 {
			if p, ok := u.Output.Address().PayloadPayload().(common.AddressPayloadKeyHash); ok {
				// Signers.Add merges repeats and preserves the node's order.
				keys = append(keys, p.Hash.String())
			}
		}
	}
	var absent int
	var sample []string
	for _, ref := range t.refs {
		if _, ok := present[ref]; !ok {
			absent++
			if len(sample) < 3 {
				sample = append(sample, ref)
			}
		}
	}
	if absent != 0 {
		if absent > 3 {
			sample = append(sample, "…")
		}
		return nil, fmt.Errorf("The node does not have %d of the %d outputs that the transaction spends or reads (%s). They are spent or not confirmed yet, so the ledger refuses the transaction.", absent, len(t.refs), strings.Join(sample, ", "))
	}
	return keys, nil
}

func (s *service) request(ctx context.Context, txHex, caller string) (string, error) {
	p, err := s.prepare(ctx, txHex, s.now().UnixMilli())
	if err != nil {
		return failure(fmt.Errorf("%w Nothing was sent.", err)), nil
	}
	agent, host := did(p.grant.Delegate), p.origin
	if !shownOrigin.MatchString(host) {
		host = "a host with unusual characters"
	}
	at := agent + " at " + host
	if wait, callerLimited := s.limiter.check(p.origin, caller, s.now); wait > 0 {
		next := fmt.Sprintf("Nothing was sent. Try again in %d s.", (wait+999)/1000)
		if callerLimited {
			return failure(fmt.Errorf("Too many requests from this caller went to %s in the last minute: this server allows %d a minute from one caller to one host. %s", host, callerOriginLimit, next)), nil
		}
		return failure(fmt.Errorf("Too many requests went to %s in the last minute: this server sends at most %d a minute to one host, for all callers together. %s", host, originLimit, next)), nil
	}
	status, raw, err := s.send(ctx, http.MethodPost, p.origin+cosignPath, http.Header{
		"Content-Type": {"application/json"}, "Accept": {"application/json"}, "User-Agent": {"vector-mcp-builder/" + server.Version},
	}, []byte(`{"transaction":"`+p.hex+`"}`), maxResponseBytes, callTimeout)
	if err != nil {
		return failure(callFailure(agent, at, err)), nil
	}
	answer, err := transactionIn(at, status, raw)
	if err != nil {
		return failure(err), nil
	}
	witness, err := p.witnessFrom(answer)
	if err != nil {
		return failure(fmt.Errorf("The answer of the agent of %s is refused: %w. Nothing from the agent is used.", at, err)), nil
	}
	return resultText(p, agent, host, witness)
}

func callFailure(agent, at string, err error) error {
	var why string
	switch {
	case errors.Is(err, outbound.ErrRedirect):
		return fmt.Errorf("The agent of %s could not be used: the agent answered with a redirect, which is not followed. The host received the transaction.", at)
	case errors.Is(err, outbound.ErrPrivateAddress):
		return fmt.Errorf("Could not ask the agent of %s: the agent host resolves to a private or reserved address, which is refused. Nothing was sent.", agent)
	case errors.Is(err, outbound.ErrNotResolved), errors.Is(err, outbound.ErrDNS):
		return fmt.Errorf("Could not ask the agent of %s: the host does not resolve. Nothing was sent.", agent)
	case errors.Is(err, outbound.ErrMalformedURL), errors.Is(err, outbound.ErrScheme), errors.Is(err, outbound.ErrCredentials):
		return fmt.Errorf("Could not ask the agent of %s: the endpoint did not pass the outbound URL checks. Nothing was sent.", agent)
	case errors.Is(err, outbound.ErrTimeout):
		why = fmt.Sprintf("the agent did not answer within %d s", callTimeout/time.Second)
	case errors.Is(err, outbound.ErrTooLarge):
		why = fmt.Sprintf("the agent's answer is over the %d byte limit", maxResponseBytes)
	default:
		why = "the request to the agent failed (network error)"
	}
	return fmt.Errorf("Could not ask the agent of %s: %s. It may have received the transaction; you can ask again.", at, why)
}

func failure(err error) string {
	const action = "request a delegation co-signature"
	var r *agentRefusal
	if errors.As(err, &r) && r.code != "" {
		return render.Failure(action, err, refusalCodes[r.code].tip)
	}
	return render.Failure(action, err,
		"Give txCbor as vector_build_delegation_delegate returned it, signed by the delegator (vector_signer_sign { txCbor }), before its validity window ends",
		"The delegate agent must serve POST /cosign/delegate (route contract, version 2); ask its operator when it does not",
		"vector_get_agent_profile { agent_id } shows the record of the delegate, with its status, its keys and its endpoint",
	)
}

type agentRefusal struct {
	at     string
	status int
	code   string // Only the six known codes can enter the text result.
}

var refusalCodes = map[string]struct{ text, tip string }{
	"not_a_delegation":      {"the transaction is not a Delegate transaction", "Give the transaction that vector_build_delegation_delegate returned, signed by the delegator, not another transaction"},
	"not_for_this_agent":    {"the delegation does not name this agent and one of its own delegation keys", "The agent signs only for a delegation that names it and one of its own delegation keys: check the delegate and delegate_key of the build"},
	"key_in_use":            {"the delegate key is in use: the agent signed another transaction for it whose window is still open, or a live delegation uses it", "The delegate key is in use: build again with another delegation key that the delegate lists, or ask again with the same transaction (the route gives the same answer for the same transaction). Only the delegator of a live delegation that uses the key, or the delegator of one of its ancestors, can end it (vector_build_delegation_undelegate)"},
	"principal_not_allowed": {"the agent does not accept delegations from this delegator", "The agent accepts delegations only from the principals that its operator allows: ask the operator, or use another delegator"},
	"spends_agent_funds":    {"the transaction spends funds of the agent", "The transaction spends funds of the agent: build it again with a wallet that is yours (changeAddress)"},
	"expired":               {"the validity window of the transaction has ended", "The validity window of the transaction has ended: build the transaction again"},
}

func (r *agentRefusal) Error() string {
	if r.code != "" {
		return fmt.Sprintf("The agent of %s refused the transaction with %s (HTTP %d): %s. Nothing was signed.", r.at, r.code, r.status, refusalCodes[r.code].text)
	}
	return fmt.Sprintf("The agent of %s refused the transaction (HTTP %d). Nothing was signed.", r.at, r.status)
}

func transactionIn(at string, status int, raw []byte) (string, error) {
	var obj map[string]json.RawMessage
	object := json.Unmarshal(raw, &obj) == nil && obj != nil
	text := func(name string) (string, bool) {
		v := obj[name]
		if !object || len(v) == 0 || v[0] != '"' {
			return "", false
		}
		var value string
		err := json.Unmarshal(v, &value)
		return value, err == nil
	}
	if status == http.StatusOK {
		if !object {
			return "", fmt.Errorf("The answer of the agent of %s is not what the route contract says: its answer is not a JSON object. Nothing from the agent is used.", at)
		}
		if tx, ok := text("transaction"); ok {
			return tx, nil
		}
		return "", fmt.Errorf("The answer of the agent of %s is not what the route contract says: its answer has no \"transaction\" text. Nothing from the agent is used.", at)
	}
	code, hasCode := text("error")
	_, known := refusalCodes[code]
	noRoute := status == http.StatusNotFound || status == http.StatusMethodNotAllowed
	if status >= 400 && status < 500 && hasCode && (!noRoute || known) {
		if !known {
			code = ""
		}
		return "", &agentRefusal{at, status, code}
	}
	if noRoute {
		return "", fmt.Errorf("The agent of %s does not serve %s (HTTP %d). An agent must serve this route for the tool to work; ask its operator.", at, cosignPath, status)
	}
	if status >= 400 && status < 500 {
		return "", fmt.Errorf("The agent of %s answered HTTP %d, which is not a refusal of the route (it has no error code).", at, status)
	}
	return "", fmt.Errorf("The agent of %s answered HTTP %d; the route answers 200 with the signed transaction, or a 4xx refusal with a code.", at, status)
}
