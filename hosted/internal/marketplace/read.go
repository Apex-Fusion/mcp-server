package marketplace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	textunicode "golang.org/x/text/encoding/unicode"
)

const (
	manifestMaxBytes = 256 << 10
	manifestTimeout  = 15 * time.Second
	fleetListMark    = "not hireable through these tools (fleet route)"
)

// RegisterReads installs the three keyless marketplace read tools.
func RegisterReads(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_marketplace_list_capabilities"] = func(ctx context.Context, _ json.RawMessage) (string, error) {
		return listCapabilities(ctx, c)
	}
	tools["vector_marketplace_list_suppliers"] = func(ctx context.Context, args json.RawMessage) (string, error) {
		return listSuppliers(ctx, c, args)
	}
	tools["vector_marketplace_get_supplier"] = func(ctx context.Context, args json.RawMessage) (string, error) {
		var input struct {
			Ref string `json:"advert_ref"`
		}
		if err := json.Unmarshal(args, &input); err != nil {
			return "", err
		}
		return getSupplier(ctx, c, d, input.Ref)
	}
}

func listCapabilities(ctx context.Context, c *provider.Client) (string, error) {
	fail := func(err error) (string, error) {
		return render.Failure("list capabilities", err, "The public indexer may be unreachable; retry in a minute"), nil
	}
	rows, err := indexerList[json.RawMessage](ctx, c, "/capabilities", "list capabilities", indexerMaxBytes)
	if err != nil {
		return fail(err)
	}
	var md strings.Builder
	md.WriteString("# Marketplace capabilities\n\n| capability_id | suppliers |\n|---|---|\n")
	for i, raw := range rows {
		var row struct {
			ID    string      `json:"capability_id"`
			Count json.Number `json:"supplier_count"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			observe.Fail(ctx)
			return fail(errors.New("list capabilities: the indexer returned an invalid capability row"))
		}
		if i > 0 {
			md.WriteByte('\n')
		}
		fmt.Fprintf(&md, "| `%s` | %s |", render.Cell(row.ID, 80), render.Cell(row.Count.String(), 80))
	}
	md.WriteString("\n\nNext: vector_marketplace_list_suppliers { capability_id }.")
	return render.WithJSON(md.String(), rows)
}

type supplierListItem struct {
	Ref             string  `json:"advert_ref"`
	AgentID         *string `json:"agent_id"`
	DID             *string `json:"did"`
	Supplier        string  `json:"supplier_pkh"`
	Capability      string  `json:"capability_id"`
	Model           string  `json:"model"`
	Price           string  `json:"price_lovelace"`
	SupplierBond    string  `json:"supplier_bond_lovelace"`
	BuyerBond       string  `json:"buyer_bond_lovelace"`
	MaxProcessingMS int64   `json:"max_processing_ms"`
	Status          *string `json:"status,omitempty"`
	LastSeen        *string `json:"last_seen_iso"`
	Endpoint        string  `json:"endpoint_url"`
	DetailURI       string  `json:"detail_uri"`
	Fleet           bool    `json:"fleet_route"`
}

func listSuppliers(ctx context.Context, c *provider.Client, args json.RawMessage) (string, error) {
	input := struct {
		Capability string `json:"capability_id"`
		OnlyFree   bool   `json:"only_free"`
		Limit      int    `json:"limit"`
	}{OnlyFree: true, Limit: 20}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &input); err != nil {
			return "", err
		}
	}
	rows, err := fetchSuppliers(ctx, c, input.Capability, input.OnlyFree)
	if err != nil {
		return render.Failure("list suppliers", err, "The public indexer may be unreachable; retry in a minute", "Try without capability_id to see everything"), nil
	}
	if len(rows) == 0 {
		text := "No suppliers found"
		if input.Capability != "" {
			text += " for " + render.Cell(input.Capability, 80)
		}
		if input.OnlyFree {
			text += " with status free"
		}
		return render.WithJSON(text+".", []supplierListItem{})
	}
	rows = rows[:min(len(rows), input.Limit)]
	var md strings.Builder
	md.WriteString("# Marketplace suppliers\n\nThe buyer locks price + supplier bond + buyer bond; on Accept the supplier receives price + supplier bond and the buyer bond returns to the buyer.\n\n| advert_ref | agent DID | capability | model | price | bonds (supplier / buyer) | window | status | last seen | endpoint |\n|---|---|---|---|---|---|---|---|---|---|")
	items := make([]supplierListItem, 0, len(rows))
	for i := range rows {
		s := &rows[i]
		item := supplierListItem{
			Ref: s.Ref, Supplier: s.Supplier, Capability: s.Capability, Model: s.Model,
			Price: s.Price.String(), SupplierBond: s.SupplierBond.String(), BuyerBond: s.BuyerBond.String(),
			MaxProcessingMS: s.MaxProcessingMS, LastSeen: s.LastSeen, Endpoint: s.Endpoint, DetailURI: s.DetailURI,
			Fleet: FleetCapability(s.Capability),
		}
		did := "-"
		if s.AgentID != "" {
			did = "did:vector:" + s.AgentID
			item.AgentID, item.DID = &s.AgentID, &did
		}
		if s.statusReported {
			item.Status = &s.Status
		}
		capability := render.Cell(s.Capability, 80)
		if item.Fleet {
			capability += " - " + fleetListMark
		}
		seen := "-"
		if s.LastSeen != nil {
			seen = render.Cell(*s.LastSeen, 80)
		}
		fmt.Fprintf(&md, "\n| `%s` | %s | %s | %s | %s | %s / %s | %d s | %s | %s | %s |",
			render.Cell(s.Ref, 80), did, capability, render.Cell(s.Model, 80),
			decimalUnits(item.Price), decimalUnits(item.SupplierBond), decimalUnits(item.BuyerBond), roundedSeconds(s.MaxProcessingMS),
			render.Cell(s.Status, 80), seen, render.Cell(EndpointHost(s.Endpoint), 80))
		items = append(items, item)
	}
	return render.WithJSON(md.String(), items)
}

func roundedSeconds(ms int64) int64 {
	seconds, remainder := ms/1_000, ms%1_000
	if remainder >= 500 {
		return seconds + 1
	}
	if remainder < -500 {
		return seconds - 1
	}
	return seconds
}

// EndpointHost is a display helper, not an outbound URL check. For a URL it
// omits credentials and path. If parsing fails it returns the original text.
func EndpointHost(endpoint string) string {
	if host := outbound.URLHost(endpoint); host != "" {
		return host
	}
	// A valid hostless URL has an empty host. Keep malformed text as given.
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err == nil && u.IsAbs() {
		switch u.Scheme {
		case "http", "https", "ws", "wss", "ftp":
		default:
			return u.Host
		}
	}
	return endpoint
}

func decimalUnits(decimal string) string {
	digits, negative := strings.CutPrefix(decimal, "-")
	sign := ""
	if negative {
		sign = "-"
	}
	if place := len(digits) - 6; place > 0 {
		return sign + digits[:place] + "." + digits[place:]
	}
	return sign + "0." + "000000"[:6-len(digits)] + digits
}

func getSupplier(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (string, error) {
	read, err := readAdvert(ctx, c, d, ref)
	if err != nil {
		var refusal *AdvertRefusal
		if errors.As(err, &refusal) {
			return render.WithJSON(refusal.Error(), map[string]string{"error": refusal.Error()})
		}
		return render.Failure("read advert", err, "Koios may be unreachable; retry in a minute"), nil
	}
	// The indexer tracks one live advert per supplier key. Its status only
	// describes the exact output it names.
	live, err := fetchSupplier(ctx, c, read.Supplier)
	if err != nil || live != nil && !strings.EqualFold(live.Ref, read.Ref) {
		live = nil
	}
	var manifest supplierManifest
	if read.DetailURI != "" {
		header := http.Header{"Accept": {"application/json"}}
		status, body, err := outbound.Do(ctx, http.MethodGet, read.DetailURI, header, nil, manifestMaxBytes, manifestTimeout)
		manifest = parseSupplierManifest(status, body, err)
		if err == nil && manifest.err != "" && (status < 400 || status >= 500) {
			observe.Fail(ctx)
		}
	}
	return renderSupplier(read, live, manifest)
}

type supplierManifest struct {
	body json.RawMessage
	hash string
	err  string
}

func parseSupplierManifest(status int, body []byte, err error) supplierManifest {
	if err != nil {
		why, _ := supplierFailure(err, manifestMaxBytes, manifestTimeout)
		return supplierManifest{err: why}
	}
	if status != http.StatusOK {
		return supplierManifest{err: fmt.Sprintf("the supplier answered %d", status)}
	}
	text := body
	if !utf8.Valid(text) {
		text, _ = textunicode.UTF8.NewDecoder().Bytes(body)
	}
	if !json.Valid(text) {
		return supplierManifest{err: "its answer is not JSON"}
	}
	hash := sha256.Sum256(body)
	return supplierManifest{body: json.RawMessage(text), hash: hex.EncodeToString(hash[:])}
}

func renderSupplier(read advertRead, live *SupplierRow, manifest supplierManifest) (string, error) {
	a, wide := read.Advert, read.Wide
	var md strings.Builder
	fmt.Fprintf(&md, "# Advert %s\n\n", read.Ref)
	var id, did *string
	if a.AgentID != "" {
		id = &a.AgentID
		value := "did:vector:" + a.AgentID
		did = &value
		fmt.Fprintf(&md, "- **Agent DID:** %s (identity-marketplace advert: its agent's record lists the supplier key and the capability)\n", value)
	}
	price, priceUnits := advertAmount(a.Price, wide.Price)
	supplierBond, supplierBondUnits := advertAmount(a.SupplierBond, wide.SupplierBond)
	buyerBond, buyerBondUnits := advertAmount(a.BuyerBond, wide.BuyerBond)
	fmt.Fprintf(&md, "- **Capability:** `%s`\n- **Model:** %s\n- **Supplier key hash:** `%s`\n", render.Cell(a.Capability, 80), render.Cell(a.Model, 80), a.Supplier)
	fmt.Fprintf(&md, "- **Price:** %s · **Bonds:** supplier %s, buyer %s\n", priceUnits, supplierBondUnits, buyerBondUnits)
	fmt.Fprintf(&md, "- **Processing window:** %d ms · **Max output tokens:** %d\n", a.MaxProcessingMS, a.MaxOutputTokens)
	uri := render.Cell(a.DetailURI, 80)
	if uri == "" {
		uri = "(none)"
	}
	fmt.Fprintf(&md, "- **Endpoint:** %s\n- **Detail URI:** %s · **Detail hash:** `%s`\n- **Manifest:** ", render.Cell(a.Endpoint, 80), uri, a.DetailHash)
	var matches *bool
	var manifestError, manifestHash *string
	switch {
	case manifest.err != "":
		manifestError = &manifest.err
		fmt.Fprintf(&md, "could not be fetched (%s); the detail hash could not be checked", manifest.err)
	case manifest.hash == "":
		md.WriteString("none (the advert has no Detail URI)")
	default:
		manifestHash = &manifest.hash
		match := manifest.hash == a.DetailHash
		matches = &match
		if match {
			md.WriteString("fetched from the Detail URI: the supplier's own JSON; the sha256 of its bytes matches the advert's detail hash (the full text is in the JSON block)")
		} else {
			fmt.Fprintf(&md, "fetched from the Detail URI: the supplier's own JSON, but it is NOT the file the advert committed to: the sha256 of its bytes is `%s` and the advert's detail hash is `%s` (the full text is in the JSON block)", manifest.hash, render.Cell(a.DetailHash, 80))
		}
	}
	advertisedAt, advertisedText := readAdvertTime(a.AdvertisedAt, wide.AdvertisedAt)
	fmt.Fprintf(&md, "\n- **Advertised at:** %s · **Status on chain:** %s", advertisedText, a.Status)
	if read.Spent != nil && *read.Spent {
		md.WriteString(" (UTxO spent: retired or updated)")
	}
	md.WriteString("\n- **Indexer status:** ")
	var indexerStatus, lastSeenISO *string
	if live == nil {
		md.WriteString("not confirmed by the indexer for this advert")
	} else {
		if live.statusReported {
			indexerStatus = &live.Status
		}
		lastSeenISO = live.LastSeen
		seen := "-"
		if lastSeenISO != nil {
			seen = render.Cell(*lastSeenISO, 80)
		}
		fmt.Fprintf(&md, "%s, last seen %s", render.Cell(live.Status, 80), seen)
	}
	return render.WithJSON(md.String(), map[string]any{
		"advert_ref": read.Ref, "supplier_pkh": a.Supplier, "capability_id": a.Capability, "model": a.Model,
		"max_output_tokens": a.MaxOutputTokens, "max_processing_ms": a.MaxProcessingMS, "price_lovelace": price,
		"supplier_bond_lovelace": supplierBond, "buyer_bond_lovelace": buyerBond, "endpoint_url": a.Endpoint,
		"detail_uri": a.DetailURI, "detail_hash": a.DetailHash, "advertised_at": advertisedAt, "status": a.Status,
		"layout": read.Layout, "agent_id": id, "did": did, "is_spent": read.Spent, "indexer_status": indexerStatus,
		"last_seen_iso": lastSeenISO, "manifest": manifest.body, "manifest_error": manifestError,
		"manifest_sha256": manifestHash, "manifest_hash_matches": matches,
	})
}

func advertAmount(n int64, wide *big.Int) (string, string) {
	if wide != nil {
		decimal := wide.String()
		return decimal, decimalUnits(decimal)
	}
	return strconv.FormatInt(n, 10), render.Units(n)
}

func readAdvertTime(ms int64, wide *big.Int) (any, string) {
	const maxJSDate = 8_640_000_000_000_000
	if wide == nil && ms >= -maxJSDate && ms <= maxJSDate {
		at := time.UnixMilli(ms).UTC()
		if year := at.Year(); year < 0 || year > 9_999 {
			return ms, fmt.Sprintf("%+07d-%s", year, at.Format("01-02T15:04:05.000Z"))
		}
		return ms, at.Format("2006-01-02T15:04:05.000Z")
	}
	n := float64(ms)
	if wide != nil {
		n, _ = wide.Float64()
	}
	if math.IsInf(n, 1) {
		return nil, "Infinity"
	}
	if math.IsInf(n, -1) {
		return nil, "-Infinity"
	}
	text, _ := json.Marshal(n)
	return n, string(text)
}
