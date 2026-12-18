package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	defaultIndexerURL  = "https://mp-indexer.vector.apexfusion.org"
	indexerTimeout     = 10 * time.Second
	indexerRedirects   = 20
	indexerMaxBytes    = 32 << 20
	escrowsMaxBytes    = 8 << 20
	indexerListingNote = "The builder refuses this. No contract checks the listing when the payment lands. A supplier may not serve the job of an advert that is not listed, and then the funds stay locked until deliver_by."
)

// SupplierRow holds the indexer's account of an advert, not proof of its
// existence or the state of its record. AgentID is empty unless the row names
// a 32-byte lowercase hexadecimal identifier.
type SupplierRow struct {
	Ref              string  `json:"utxo_ref"`
	Supplier         string  `json:"supplier_pkh"`
	Capability       string  `json:"capability_id"`
	Model            string  `json:"model"`
	Endpoint         string  `json:"endpoint_url"`
	DetailURI        string  `json:"detail_uri"`
	DetailHash       string  `json:"detail_hash"`
	Status           string  `json:"status"`
	AdvertStatus     string  `json:"advert_status"`
	CurrentEscrowRef *string `json:"current_escrow_ref"`
	LastSeen         *string `json:"last_seen_iso"`
	MaxOutputTokens  int64   `json:"max_output_tokens"`
	MaxProcessingMS  int64   `json:"max_processing_ms"`
	AdvertisedAt     int64   `json:"advertised_at"`
	CreatedSlot      int64   `json:"created_slot"`
	AgentID          string  `json:"agent_id"`
	Price            big.Int `json:"-"`
	SupplierBond     big.Int `json:"-"`
	BuyerBond        big.Int `json:"-"`
	statusReported   bool
}

type indexerAmount big.Int

func (n *indexerAmount) UnmarshalJSON(raw []byte) error {
	var text string
	switch raw[0] {
	case 'n': // null; the indexer predates some of these fields.
		return nil
	case '"':
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		text = strings.TrimSpace(text)
	default:
		text = string(raw)
	}
	if text == "" {
		return nil
	}
	base := 10
	if len(text) >= 2 && text[0] == '0' {
		switch text[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 10 {
			text = text[2:]
			if strings.HasPrefix(text, "+") || strings.HasPrefix(text, "-") {
				return errors.New("indexer returned an invalid lovelace amount")
			}
		}
	}
	if _, ok := (*big.Int)(n).SetString(text, base); !ok {
		return errors.New("indexer returned an invalid lovelace amount")
	}
	return nil
}

func (s *SupplierRow) UnmarshalJSON(raw []byte) error {
	type fields SupplierRow
	var wire struct {
		*fields
		AgentID      json.RawMessage `json:"agent_id"`
		Status       *string         `json:"status"`
		Price        *indexerAmount  `json:"price_lovelace"`
		SupplierBond *indexerAmount  `json:"supplier_bond_lovelace"`
		BuyerBond    *indexerAmount  `json:"buyer_bond_lovelace"`
	}
	*s = SupplierRow{}
	wire.fields = (*fields)(s)
	wire.Price = (*indexerAmount)(&s.Price)
	wire.SupplierBond = (*indexerAmount)(&s.SupplierBond)
	wire.BuyerBond = (*indexerAmount)(&s.BuyerBond)
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	var id string
	if len(wire.AgentID) > 0 && json.Unmarshal(wire.AgentID, &id) == nil && len(id) == 64 && strings.IndexFunc(id, outsideLowerHex) < 0 {
		s.AgentID = id
	}
	if wire.Status != nil {
		s.Status, s.statusReported = *wire.Status, true
	}
	return nil
}

func outsideLowerHex(r rune) bool {
	return (r < '0' || r > '9') && (r < 'a' || r > 'f')
}

// FetchSuppliers returns all listed suppliers, cheapest first and then most
// recently seen first. The indexer does not filter or paginate this endpoint.
func FetchSuppliers(ctx context.Context, c *provider.Client) ([]SupplierRow, error) {
	return fetchSuppliers(ctx, c, "", false)
}

func fetchSuppliers(ctx context.Context, c *provider.Client, capability string, onlyFree bool) ([]SupplierRow, error) {
	rows, err := indexerList[SupplierRow](ctx, c, "/suppliers", "list suppliers", indexerMaxBytes)
	if err != nil {
		return nil, err
	}
	if capability != "" || onlyFree {
		rows = slices.DeleteFunc(rows, func(row SupplierRow) bool {
			return capability != "" && row.Capability != capability || onlyFree && row.Status != "free"
		})
	}
	slices.SortStableFunc(rows, func(a, b SupplierRow) int {
		if price := a.Price.Cmp(&b.Price); price != 0 {
			return price
		}
		return strings.Compare(lastSeen(b.LastSeen), lastSeen(a.LastSeen))
	})
	return rows, nil
}

func lastSeen(at *string) string {
	if at == nil {
		return ""
	}
	return *at
}

func fetchSupplier(ctx context.Context, c *provider.Client, pkh string) (*SupplierRow, error) {
	const op = "get supplier"
	data, err := indexerGet(ctx, c, "/suppliers/"+url.PathEscape(pkh), op, indexerMaxBytes, true)
	if err != nil || data == nil {
		return nil, err
	}
	var row SupplierRow
	if err := indexerDecode(ctx, data, '{', op, &row); err != nil {
		return nil, err
	}
	return &row, nil
}

// AssertIndexerLists checks the exact output reference and agent, not a
// different advert from the same supplier. A builder still checks the record
// over its transaction's validity window.
func AssertIndexerLists(ctx context.Context, c *provider.Client, ref, agentID string) error {
	rows, err := indexerList[json.RawMessage](ctx, c, "/suppliers", "list suppliers", indexerMaxBytes)
	if err != nil {
		return fmt.Errorf("Could not ask the marketplace indexer whether advert %s is listed: %w", ref, err)
	}
	for _, raw := range rows {
		var head struct {
			Ref string `json:"utxo_ref"`
		}
		if err := json.Unmarshal(raw, &head); err != nil || !strings.EqualFold(head.Ref, ref) {
			continue
		}
		var row SupplierRow
		if err := indexerDecode(ctx, raw, '{', "list suppliers", &row); err != nil {
			return fmt.Errorf("Could not ask the marketplace indexer whether advert %s is listed: %w", ref, err)
		}
		if row.AgentID == "" || row.AgentID != agentID {
			return fmt.Errorf("The marketplace indexer lists advert %s with another agent than the one its datum names; refusing to hire it. The builder refuses this: it is a rule of the builder, not of a contract.", ref)
		}
		return nil
	}
	return fmt.Errorf("Advert %s is not listed by the marketplace indexer: an identity-marketplace advert is listed only when its supplier key signed it and its agent passes the listing rule (Part 2 Section 6.2). Refusing to hire it. %s", ref, indexerListingNote)
}

// Escrow rows only suggest outputs to read from the chain. Keep each row raw;
// only its consumer decides whether the row can be used as a candidate.
func fetchEscrows(ctx context.Context, c *provider.Client, buyer string) ([]json.RawMessage, error) {
	return indexerList[json.RawMessage](ctx, c, "/escrows?buyer="+url.QueryEscape(buyer), "list escrows", escrowsMaxBytes)
}

func indexerList[T any](ctx context.Context, c *provider.Client, path, op string, limit int64) ([]T, error) {
	data, err := indexerGet(ctx, c, path, op, limit, false)
	if err != nil {
		return nil, err
	}
	var rows []T
	if err := indexerDecode(ctx, data, '[', op, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func indexerDecode(ctx context.Context, data []byte, first byte, op string, dest any) error {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(data) != 0 && data[0] == first && json.Unmarshal(data, dest) == nil {
		return nil
	}
	observe.Fail(ctx)
	if len(data) != 0 && data[0] != first && json.Valid(data) {
		shape := "list"
		if first == '{' {
			shape = "object"
		}
		return fmt.Errorf("%s: indexer returned a non-%s response", op, shape)
	}
	return fmt.Errorf("%s: response was not valid JSON", op)
}

func indexerGet(ctx context.Context, c *provider.Client, path, op string, limit int64, allowMissing bool) (_ []byte, err error) {
	defer observe.Upstream(ctx, time.Now())
	defer func() {
		if err != nil {
			observe.Fail(ctx)
		}
	}()
	base := os.Getenv("VECTOR_MARKETPLACE_INDEXER_URL")
	if base == "" {
		base = defaultIndexerURL
	}
	ctx, cancel := context.WithTimeout(ctx, indexerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil || req.URL.Host == "" || req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("%s: invalid indexer endpoint URL", op)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "vector-mcp-builder")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	// The shared provider client does not follow redirects. Only indexer GETs
	// may follow one, with the same client transport and deadline.
	indexer := *client
	indexer.CheckRedirect = checkIndexerRedirect
	resp, err := indexer.Do(req)
	if err != nil {
		if indexerTimedOut(err) {
			return nil, fmt.Errorf("%s: the indexer did not answer in time", op)
		}
		return nil, fmt.Errorf("%s: indexer request failed (network error)", op)
	}
	defer resp.Body.Close()
	if allowMissing && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s: indexer answered %d", op, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%s: the answer is over the %d byte limit", op, limit)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: the answer is over the %d byte limit", op, limit)
	}
	if indexerTimedOut(err) {
		if op == "list escrows" {
			return nil, fmt.Errorf("%s: indexer list read timed out after %d bytes", op, len(data))
		}
		return nil, fmt.Errorf("%s: the answer timed out before it was read in full", op)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: response was not valid JSON", op)
	}
	return data, nil
}

func checkIndexerRedirect(req *http.Request, via []*http.Request) error {
	origin, next := via[0].URL, req.URL
	if len(via) > indexerRedirects || req.Method != http.MethodGet || next.User != nil ||
		origin.Scheme != next.Scheme || indexerPort(origin) != indexerPort(next) {
		return http.ErrUseLastResponse
	}
	a, b := origin.Hostname(), next.Hostname()
	// Unicode case folding can equate two distinct DNS names. Fold only
	// ASCII; for an IDN require the same spelling in both URLs.
	nonASCII := func(r rune) bool { return r > unicode.MaxASCII }
	if a != b && (strings.ContainsFunc(a, nonASCII) || strings.ContainsFunc(b, nonASCII) || !strings.EqualFold(a, b)) {
		return http.ErrUseLastResponse
	}
	return nil
}

func indexerPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func indexerTimedOut(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &netErr) && netErr.Timeout()
}
