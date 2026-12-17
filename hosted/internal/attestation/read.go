package attestation

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	defaultPage = 20
	maxPage     = 50
	koiosPage   = 500
	maxRows     = 5_000
)

type view struct {
	id, ref, lovelace string
	a                 datum
}

type entry struct {
	view
	utxo common.Utxo
}

// find confirms the Koios hint on Ogmios. The address scan in FindToken
// handles an output that Koios has not indexed, or that is already spent.
func (f family) find(ctx context.Context, id string, readWide bool) (*entry, error) {
	var decoded [32]byte
	if !fixedHex(id, decoded[:]) || id != strings.ToLower(id) {
		return nil, fmt.Errorf("%q is not an identifier (64 lowercase hex characters).", id)
	}
	u, err := ledger.FindToken(ctx, f.c, f.d.AttestationAddress, f.d.AttestationHash, id)
	if err != nil || u == nil {
		return nil, err
	}
	ref := ledger.Ref(*u)
	inline := u.Output.Datum()
	if inline == nil {
		return nil, fmt.Errorf("The attestation %s (%s) has no inline datum.", id, ref)
	}
	a, err := datumFromData(inline.Data, readWide)
	if err != nil {
		return nil, fmt.Errorf("The attestation %s (%s) does not decode: %w", id, ref, err)
	}
	return &entry{view: view{id: id, ref: ref, lovelace: u.Output.Amount().String(), a: a}, utxo: *u}, nil
}

type issuerKind uint8

const (
	issuerDID issuerKind = iota
	issuerKeyHash
	issuerIDOrKey
)

type issuerFilter struct {
	kind  issuerKind
	value string
	hash  string
}

func parseIssuer(input string) (*issuerFilter, error) {
	t := strings.TrimSpace(input)
	if len(t) >= 4 && strings.EqualFold(t[:4], "did:") {
		id, err := ledger.Identifier(t)
		if err != nil {
			return nil, err
		}
		return &issuerFilter{kind: issuerDID, value: id}, nil
	}
	var bytes [32]byte
	if fixedHex(t, bytes[:28]) {
		return &issuerFilter{kind: issuerKeyHash, hash: strings.ToLower(t)}, nil
	}
	if fixedHex(t, bytes[:]) {
		hex := strings.ToLower(t)
		return &issuerFilter{kind: issuerIDOrKey, value: hex, hash: identity.KeyHash(hex)}, nil
	}
	return nil, errors.New("The issuer must be a DID (did:vector:<64 hex>), a key hash (56 hex), or 64 hex that name an issuer identifier or an Ed25519 public key.")
}

func (i *issuerFilter) matches(a datum) bool {
	switch {
	case i == nil:
		return true
	case i.kind == issuerDID:
		return a.IssuerID == i.value
	case i.kind == issuerIDOrKey && a.IssuerID == i.value:
		return true
	default:
		return identity.KeyHash(a.Issuer) == i.hash
	}
}

type listQuery struct {
	subject       string
	issuer        *issuerFilter
	attType       *int64
	offset, limit int
}

func (q listQuery) named() bool { return q.subject != "" || q.issuer != nil }

func (q listQuery) datumBytes() string {
	if q.subject != "" {
		return q.subject
	}
	if q.issuer != nil {
		return q.issuer.value // A key hash is not stored in the datum.
	}
	return ""
}

func (q listQuery) matches(a datum) bool {
	return (q.subject == "" || q.subject == a.Subject) && (q.attType == nil || *q.attType == a.Type) && q.issuer.matches(a)
}

type listPage struct {
	items       []view
	total, next *int
}

func (f family) credentialPage(ctx context.Context, datumBytes string, offset, limit int) ([]json.RawMessage, error) {
	policy := f.d.AttestationHash
	query := url.Values{
		"order":      {"tx_hash.asc,tx_index.asc"},
		"offset":     {strconv.Itoa(offset)},
		"limit":      {strconv.Itoa(limit)},
		"asset_list": {`cs.[{"policy_id":"` + policy + `"}]`},
	}
	if datumBytes != "" {
		query.Set("inline_datum->>bytes", "like.*"+datumBytes+"*")
	}
	body := struct {
		Credentials []string `json:"_payment_credentials"`
		Extended    bool     `json:"_extended"`
	}{[]string{policy}, true}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var rows []json.RawMessage
	const route = "credential_utxos"
	if err := f.c.KoiosLimited(ctx, route+"?"+query.Encode(), body, &rows, provider.KoiosAnswerBytes); err != nil {
		return nil, errors.New(provider.KoiosFailure(route, err))
	}
	return rows, nil
}

func (f family) list(ctx context.Context, q listQuery) (listPage, error) {
	if q.offset < 0 {
		return listPage{}, errors.New("offset must be a whole number of at least 0")
	}
	if q.limit < 1 || q.limit > maxPage {
		return listPage{}, fmt.Errorf("limit must be a whole number from 1 to %d", maxPage)
	}
	if !q.named() {
		if q.attType != nil {
			return listPage{}, errors.New("A type narrows a list by subject or by issuer: name one of them.")
		}
		rows, err := f.credentialPage(ctx, "", q.offset, q.limit+1)
		if err != nil {
			return listPage{}, err
		}
		page := listPage{}
		if len(rows) > q.limit {
			rows = rows[:q.limit]
			page.next = new(q.offset + q.limit)
		}
		page.items, err = f.matchingRows(ctx, q, rows, make(map[string]struct{}, len(rows)), nil)
		return page, err
	}
	datumBytes := q.datumBytes()
	var found []view
	seen := make(map[string]struct{})
	for read := 0; ; {
		ask := min(koiosPage, maxRows-read)
		rows, err := f.credentialPage(ctx, datumBytes, read, ask)
		if err != nil {
			return listPage{}, err
		}
		read += len(rows)
		if read >= maxRows {
			narrow := "The list cannot read them all: read one attestation by its identifier (vector_get_attestation)."
			if datumBytes == "" {
				narrow = "A key hash alone cannot narrow the read, because a datum holds the public key and not its hash. Give the public key, the issuer DID or a subject, or read one attestation by its identifier (vector_get_attestation)."
			}
			return listPage{}, fmt.Errorf("%d or more outputs match at the script %s. %s", maxRows, f.d.AttestationHash, narrow)
		}
		found, err = f.matchingRows(ctx, q, rows, seen, found)
		if err != nil {
			return listPage{}, err
		}
		if len(rows) < ask {
			break
		}
	}
	slices.SortStableFunc(found, func(a, b view) int {
		if order := cmp.Compare(b.a.IssuedAt, a.a.IssuedAt); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})
	total := len(found)
	first, end := min(q.offset, total), min(q.offset+q.limit, total)
	page := listPage{items: found[first:end], total: &total}
	if end < total {
		page.next = &end
	}
	return page, nil
}

type koiosRow struct {
	Hash    string          `json:"tx_hash"`
	Index   *integerArg     `json:"tx_index"`
	Address json.RawMessage `json:"address"`
	Value   json.RawMessage `json:"value"`
	Assets  json.RawMessage `json:"asset_list"`
	Inline  json.RawMessage `json:"inline_datum"`
}

type koiosAsset struct {
	Policy   string `json:"policy_id"`
	Name     string `json:"asset_name"`
	Quantity string `json:"quantity"`
}

func decimal(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func canonicalDecimal(s string) string {
	if n := strings.TrimLeft(s, "0"); n != "" {
		return n
	}
	return "0"
}

// soleAsset also validates the other assets in the row. Repeated entries for
// one name are added; a second name of the attestation policy is not authentic.
func soleAsset(assets []koiosAsset, policy string) (string, bool) {
	var policyBytes [28]byte
	var name string
	found, one := false, false
	for _, a := range assets {
		if !fixedHex(a.Policy, policyBytes[:]) || !decimal(a.Quantity) || !isHex(a.Name) {
			return "", false
		}
		if !strings.EqualFold(policy, a.Policy) {
			continue
		}
		n := strings.ToLower(a.Name)
		if found && name != n {
			return "", false
		}
		found, name = true, n
		switch canonicalDecimal(a.Quantity) {
		case "0":
		case "1":
			if one {
				return "", false
			}
			one = true
		default:
			return "", false
		}
	}
	return name, one
}

func isHex(s string) bool {
	if len(s)%2 != 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c|32 >= 'a' && c|32 <= 'f') {
			return false
		}
	}
	return true
}

func (f family) matchingRows(ctx context.Context, q listQuery, rows []json.RawMessage, seen map[string]struct{}, found []view) ([]view, error) {
	for _, raw := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var row koiosRow
		var hash [32]byte
		if json.Unmarshal(raw, &row) != nil || !fixedHex(row.Hash, hash[:]) || row.Index == nil || *row.Index < 0 {
			continue
		}
		ref := strings.ToLower(row.Hash) + "#" + strconv.FormatInt(int64(*row.Index), 10)
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		var address, value string
		if json.Unmarshal(row.Address, &address) != nil || address == "" || json.Unmarshal(row.Value, &value) != nil || !decimal(value) {
			continue
		}
		if len(row.Assets) == 0 || string(row.Assets) == "null" {
			observe.Fail(ctx)
			return nil, fmt.Errorf("Koios gave the output %s with no asset list: the answer is incomplete, so its tokens are unknown", ref)
		}
		if address != f.d.AttestationAddress {
			continue
		}
		var assets []koiosAsset
		if json.Unmarshal(row.Assets, &assets) != nil {
			continue
		}
		id, authentic := soleAsset(assets, f.d.AttestationHash)
		if !authentic {
			continue
		}
		var inline struct{ Bytes string }
		if json.Unmarshal(row.Inline, &inline) != nil || inline.Bytes == "" {
			continue
		}
		wire, err := hex.DecodeString(inline.Bytes)
		if err != nil {
			continue
		}
		a, err := decodeDatum(wire, true)
		if err == nil && q.matches(a) {
			found = append(found, view{id: id, ref: ref, lovelace: canonicalDecimal(value), a: a})
		}
	}
	return found, nil
}
