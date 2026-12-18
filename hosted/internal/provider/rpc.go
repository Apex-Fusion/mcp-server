package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// RPC is for queries without a dedicated provider method. An absent result is
// never an empty ledger response.
func (c *Client) RPC(ctx context.Context, method string, params, dest any) error {
	raw, err := rpc[json.RawMessage](ctx, c, method, params)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		observe.Fail(ctx)
		return &requestError{ogmiosOperation(method), "invalid response", err}
	}
	return nil
}

var ErrInvalidTip = errors.New("The node did not report a usable chain tip.")

func (c *Client) Tip(ctx context.Context) (uint64, error) {
	raw, err := rpc[json.RawMessage](ctx, c, "queryNetwork/tip", nil)
	if err != nil {
		return 0, err
	}
	var tip struct {
		Slot *uint64 `json:"slot"`
	}
	if json.Unmarshal(raw, &tip) != nil || tip.Slot == nil || *tip.Slot > 1<<53-1 {
		observe.Fail(ctx)
		return 0, ErrInvalidTip
	}
	return *tip.Slot, nil
}

var ErrUnregistered = errors.New("reward account is not registered")

// Reward reads the entire withdrawable amount. Ogmios can omit registered
// credentials with no delegation. Only then consult the Koios account row.
func (c *Client) Reward(ctx context.Context, address string) (int64, error) {
	a, err := common.NewAddress(address)
	if err != nil || common.CheckAddressFullyConsumed(a) != nil || (a.Type() != common.AddressTypeNoneScript && a.Type() != common.AddressTypeNoneKey) {
		return 0, errors.New("invalid reward address")
	}
	key := "keys"
	if a.Type() == common.AddressTypeNoneScript {
		key = "scripts"
	}
	hash := a.StakeKeyHash().String()
	const method = "queryLedgerState/rewardAccountSummaries"
	type account struct {
		Credential string `json:"credential"`
		Rewards    struct {
			ADA struct {
				Lovelace *int64 `json:"lovelace"`
			} `json:"ada"`
		} `json:"rewards"`
	}
	summaries, err := rpc[[]account](ctx, c, method, map[string][]string{key: {hash}})
	if err != nil {
		return 0, err
	}
	for _, r := range summaries {
		if strings.EqualFold(hash, r.Credential) {
			n := r.Rewards.ADA.Lovelace
			if n == nil || *n < 0 || *n > 1<<53-1 {
				observe.Fail(ctx)
				return 0, errors.New(ogmiosOperation(method) + ": invalid response")
			}
			return *n, nil
		}
	}
	if c.KoiosURL == "" {
		return 0, errors.New("Koios URL is not configured. A reward account that Ogmios does not summarise is read from the Koios indexer. Set VECTOR_KOIOS_URL in your environment.")
	}
	var rows []struct {
		Address   string `json:"stake_address"`
		Status    string `json:"status"`
		Available string `json:"rewards_available"`
	}
	const route = "account_info"
	const operation = "Koios request failed (" + route + ")"
	if err := c.Koios(ctx, route, map[string][]string{"_stake_addresses": {address}}, &rows); err != nil {
		reason := strings.TrimPrefix(err.Error(), "Koios "+route+": ")
		if reason == "null response" || reason == "could not read response" {
			reason = "invalid response"
		}
		return 0, &requestError{operation, reason, err}
	}
	for _, row := range rows {
		if row.Address == address {
			if row.Status != "registered" {
				break
			}
			n, err := strconv.ParseUint(row.Available, 10, 63)
			if err != nil {
				observe.Fail(ctx)
				return 0, errors.New(operation + ": invalid response")
			}
			return int64(n), nil
		}
	}
	return 0, ErrUnregistered
}

type wireRPCError struct {
	Code    *int            `json:"code"`
	Message *string         `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// RPCError keeps the node verdict separate from transport failures. Only a
// complete validator list can establish a phase-two script refusal.
type RPCError struct {
	Method                     string
	Code                       int
	RPCMessage, Data           string
	DataTruncated, DataDropped bool
	summary                    string
}

func (e *RPCError) Error() string { return e.summary }

var endpoint = regexp.MustCompile(`(?i)(?:https?|wss?)://\S+`)

func (c *Client) redactor() func(string) string {
	patterns := []*regexp.Regexp{endpoint}
	for _, addr := range []string{c.OgmiosURL, c.KoiosURL, submitURL()} {
		if addr == "" {
			continue
		}
		if u, err := url.Parse(addr); err == nil && u.Hostname() != "" {
			addr = u.Hostname()
		}
		patterns = append(patterns, regexp.MustCompile("(?i)"+regexp.QuoteMeta(addr)))
	}
	return func(s string) string {
		for _, p := range patterns {
			s = p.ReplaceAllString(s, "[endpoint]")
		}
		return s
	}
}
func cut(s string, max int) (string, bool) {
	for i, r := range s {
		max -= utf16.RuneLen(r)
		if max < 0 {
			return s[:i], true
		}
	}
	return s, false
}
func cutMessage(s string) string {
	if v, clipped := cut(s, 2000); clipped {
		return v + " [truncated]"
	}
	return s
}
func (c *Client) Scrub(s string) string { return cutMessage(c.redactor()(s)) }
func (c *Client) nodeError(method, status string, wire *wireRPCError) error {
	prefix := ogmiosOperation(method) + ": "
	if wire.Code == nil || wire.Message == nil {
		if status == "" {
			status = "invalid response"
		}
		return errors.New(prefix + status)
	}
	redact := c.redactor()
	msg := cutMessage(redact(*wire.Message))
	if status == "" {
		status = fmt.Sprintf("%d %s", *wire.Code, msg)
	}
	e := &RPCError{Method: method, Code: *wire.Code, RPCMessage: msg, summary: prefix + status}
	if len(wire.Data) == 0 {
		return e
	}
	e.DataDropped = true
	if len(wire.Data) > 1<<20 {
		return e
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(wire.Data))
	dec.UseNumber()
	if dec.Decode(&value) != nil {
		return e
	}
	left := 131072
	var clean func(any, int) any
	clean = func(v any, depth int) any {
		left--
		if left < 0 {
			return nil
		}
		switch t := v.(type) {
		case string:
			left -= utf16Length(t)
			return redact(t)
		case []any:
			if depth >= 32 {
				left = -1
				return nil
			}
			for i, child := range t {
				t[i] = clean(child, depth+1)
				if left < 0 {
					return nil
				}
			}
		case map[string]any:
			if depth >= 32 {
				left = -1
				return nil
			}
			out := make(map[string]any, len(t))
			for k, child := range t {
				left -= utf16Length(k)
				out[redact(k)] = clean(child, depth+1)
				if left < 0 {
					return nil
				}
			}
			return out
		}
		return v
	}
	value = clean(value, 0)
	if left < 0 {
		return e
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(value) != nil {
		return e
	}
	e.Data, e.DataTruncated = cut(strings.TrimSuffix(b.String(), "\n"), 32768)
	e.DataDropped = false
	return e
}
func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
