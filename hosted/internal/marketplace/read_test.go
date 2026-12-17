package marketplace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/blinklabs-io/plutigo/data"
)

type marketplaceReadTransport func(*http.Request) (*http.Response, error)

func (f marketplaceReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func marketplaceReadClient(t *testing.T, answer func(*http.Request) (int, string)) *provider.Client {
	t.Helper()
	t.Setenv("VECTOR_MARKETPLACE_INDEXER_URL", "https://indexer.example/base///")
	return &provider.Client{
		KoiosURL: "https://koios.example/",
		HTTP: &http.Client{Transport: marketplaceReadTransport(func(req *http.Request) (*http.Response, error) {
			status, body := answer(req)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
		})},
	}
}

func marketplaceReadJSON[T any](t *testing.T, text string) T {
	t.Helper()
	_, payload, ok := strings.Cut(text, "\n\n```json\n")
	if !ok || !strings.HasSuffix(payload, "\n```") {
		t.Fatalf("no JSON block in %q", text)
	}
	var v T
	if err := json.Unmarshal([]byte(strings.TrimSuffix(payload, "\n```")), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMarketplaceReadsListAvailability(t *testing.T) {
	validID := strings.Repeat("ab", 32)
	rows := fmt.Sprintf(`[
		{"utxo_ref":"offline","capability_id":"llm.chat.v1","price_lovelace":"10","status":"offline","agent_id":5},
		{"utxo_ref":"older","capability_id":"work.v1","price_lovelace":"9007199254740993","status":"free","agent_id":%q,"last_seen_iso":"2026-10-13T08:00:00.000Z"},
		{"utxo_ref":"recent","capability_id":"work.v1","price_lovelace":"9007199254740993","status":"free","agent_id":%q,"last_seen_iso":"2026-10-13T09:00:00.000Z","endpoint_url":"https://SUPPLIER.example:443/v1","max_processing_ms":1500},
		{"utxo_ref":"cheaper","capability_id":"work.v1","price_lovelace":"9007199254740992","supplier_bond_lovelace":1000000,"status":"free","agent_id":null,"model":"a|b\nc"}
	]`, strings.ToUpper(validID), validID)
	c := marketplaceReadClient(t, func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/base/capabilities":
			return 200, `[{"capability_id":"a|b\nc","supplier_count":2,"new_field":true}]`
		case "/base/suppliers":
			return 200, rows
		default:
			t.Fatalf("unexpected route %s", req.URL.Path)
			return 500, ""
		}
	})
	tools := make(map[string]server.Handler)
	RegisterReads(tools, c, nil)
	ctx := context.Background()
	text, err := tools["vector_marketplace_list_capabilities"](ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps := marketplaceReadJSON[[]map[string]any](t, text)
	if len(caps) != 1 || caps[0]["new_field"] != true || !strings.Contains(text, "| `a¦b c` | 2 |") {
		t.Fatalf("wrong capability result: %s", text)
	}
	list := func(args string) (string, []supplierListItem) {
		t.Helper()
		text, err := tools["vector_marketplace_list_suppliers"](ctx, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return text, marketplaceReadJSON[[]supplierListItem](t, text)
	}
	text, suppliers := list(`{}`)
	if len(suppliers) != 3 || suppliers[0].Ref != "cheaper" || suppliers[1].Ref != "recent" || suppliers[2].Ref != "older" {
		t.Fatalf("wrong price or last-seen order: %s", text)
	}
	if suppliers[0].Model != "a|b\nc" || suppliers[0].BuyerBond != "0" || suppliers[0].SupplierBond != "1000000" ||
		suppliers[1].DID == nil || *suppliers[1].DID != "did:vector:"+validID || suppliers[2].DID != nil ||
		!strings.Contains(text, "| supplier.example |") || !strings.Contains(text, "| 2 s |") {
		t.Fatalf("wrong default-free supplier result: %s", text)
	}
	text, suppliers = list(`{"capability_id":"llm.chat.v1","only_free":false,"limit":1}`)
	if len(suppliers) != 1 || suppliers[0].Ref != "offline" || !suppliers[0].Fleet || suppliers[0].DID != nil || !strings.Contains(text, fleetListMark) {
		t.Fatalf("wrong fleet supplier result: %s", text)
	}
	text, suppliers = list(`{"capability_id":"llm.chat.v1"}`)
	if len(suppliers) != 0 || !strings.HasPrefix(text, "No suppliers found for llm.chat.v1 with status free.") {
		t.Fatalf("wrong empty result: %s", text)
	}
}

func TestMarketplaceReadsAdvertAvailability(t *testing.T) {
	const identityAddress = "addr1wxqsaczee4upnn50n9dwgw9mkph77yqp0d9p0y5ul9c6jysrv9dl5"
	hash := strings.Repeat("ab", 32)
	ref := hash + "#0"
	id := strings.Repeat("cd", 32)
	a := Advert{
		Supplier: strings.Repeat("ef", 28), Capability: "research.summary.v1", Model: "work",
		Endpoint: "https://supplier.example", DetailURI: "ipfs://example/manifest.json", DetailHash: strings.Repeat("ab", 32),
		Status: "Active", AgentID: id, Price: 500_000, SupplierBond: 1_000_000, BuyerBond: 1_200_000,
		MaxOutputTokens: 100, MaxProcessingMS: 180_000, AdvertisedAt: 1_780_000_000_000,
	}
	encoded, err := EncodeAdvert(a)
	if err != nil {
		t.Fatal(err)
	}
	d := &deployment.Deployment{AdvertAddress: identityAddress}
	address, indexedRef, indexedAgent := identityAddress, ref, id
	indexerStatus := 200
	var spent *bool
	var supplierCalls int
	c := marketplaceReadClient(t, func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/api/v1/utxo_info":
			var input struct {
				Refs     []string `json:"_utxo_refs"`
				Extended bool     `json:"_extended"`
			}
			if json.NewDecoder(req.Body).Decode(&input) != nil || len(input.Refs) != 1 || input.Refs[0] != ref || !input.Extended {
				t.Fatalf("wrong Koios request: %+v", input)
			}
			return 200, fmt.Sprintf(`[{"tx_hash":%q,"tx_index":0,"address":%q,"is_spent":%s,"inline_datum":{"bytes":%q}}]`, strings.ToUpper(hash), address, readTestSpent(spent), hex.EncodeToString(encoded))
		case "/base/suppliers/" + a.Supplier:
			supplierCalls++
			if indexerStatus != 200 {
				return indexerStatus, "<html>operator proxy error</html>"
			}
			return 200, fmt.Sprintf(`{"utxo_ref":%q,"status":"free","last_seen_iso":"2026-10-13T09:00:00.000Z"}`, indexedRef)
		case "/base/suppliers":
			return 200, fmt.Sprintf(`[null,{"utxo_ref":"other","price_lovelace":"bad"},{"utxo_ref":%q,"agent_id":%q}]`, indexedRef, indexedAgent)
		default:
			t.Fatalf("unexpected route %s", req.URL.Path)
			return 500, ""
		}
	})
	tools := make(map[string]server.Handler)
	RegisterReads(tools, c, d)
	ctx := context.Background()
	get := func() (string, map[string]any) {
		t.Helper()
		text, err := tools["vector_marketplace_get_supplier"](ctx, json.RawMessage(fmt.Sprintf(`{"advert_ref":%q}`, strings.ToUpper(hash)+"#000")))
		if err != nil {
			t.Fatal(err)
		}
		return text, marketplaceReadJSON[map[string]any](t, text)
	}
	text, result := get()
	if result["advert_ref"] != ref || result["indexer_status"] != "free" || result["is_spent"] != nil ||
		result["did"] != "did:vector:"+id || result["price_lovelace"] != "500000" ||
		result["manifest_error"] != "the supplier URL was refused by the outbound-call policy" || result["manifest_hash_matches"] != nil {
		t.Fatalf("wrong advert result: %s", text)
	}
	if _, err := ReadHireableAdvert(ctx, c, d, ref); err == nil || !strings.Contains(err.Error(), "did not report whether") {
		t.Fatalf("unreported availability did not refuse the hire: %v", err)
	}
	spent = new(bool)
	if listed, err := ListedAdvert(ctx, c, d, ref); err != nil || listed.AgentID != id {
		t.Fatalf("could not read the listed identity advert: %+v, %v", listed, err)
	}
	indexedAgent = strings.ToUpper(id)
	if err := AssertIndexerLists(ctx, c, ref, id); err == nil || !strings.Contains(err.Error(), "with another agent") {
		t.Fatalf("unusable agent identifier vouched for listing: %v", err)
	}
	*spent, indexedRef = true, hash+"#1"
	text, result = get()
	if result["indexer_status"] != nil || result["last_seen_iso"] != nil || result["is_spent"] != true || !strings.Contains(text, "UTxO spent: retired or updated") {
		t.Fatalf("status was not scoped to the same advert: %s", text)
	}
	if _, err := ReadAdvert(ctx, c, nil, ref); err == nil || !strings.Contains(err.Error(), deployment.NotConfigured) {
		t.Fatalf("wrong refusal with no identity deployment: %v", err)
	}
	callsBefore := supplierCalls
	address = "addr1not-the-advert-address"
	text, result = get()
	if result["error"] != "UTxO "+ref+" is not at the advert script address." || supplierCalls != callsBefore {
		t.Fatalf("wrong refusal or indexer lookup for an unauthenticated output: %s", text)
	}
	a.AgentID, a.DetailURI = "", ""
	legacy, err := EncodeAdvert(a)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := advertFields(legacy, advertAgentID)
	if err != nil {
		t.Fatal(err)
	}
	fields[advertTime] = data.NewInteger(new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil))
	encoded, err = plutus.Encode(plutus.Constr(0, fields...))
	if err != nil {
		t.Fatal(err)
	}
	address, indexedRef, indexerStatus = legacyAdvertAddress, ref, 503
	stats := observe.New()
	ctx, call := stats.Begin(ctx, "vector_marketplace_get_supplier")
	text, result = get()
	call.Finish(observe.OK)
	if result["indexer_status"] != nil || result["layout"] != "legacy" || result["did"] != nil ||
		result["advertised_at"] != 1e30 || !strings.Contains(text, "**Advertised at:** 1e+30") || strings.Contains(text, "operator proxy error") {
		t.Fatalf("indexer outage hid the archived legacy advert: %s", text)
	}
	var metrics strings.Builder
	stats.Write(&metrics, 0, 0)
	if !strings.Contains(metrics.String(), `vector_mcp_calls_total{family="marketplace",outcome="error"} 1`+"\n") ||
		!strings.Contains(metrics.String(), `vector_mcp_upstream_seconds_count{family="marketplace"} 2`+"\n") {
		t.Fatal("indexer outage was not counted as provider work and a failed call")
	}
}

func TestMarketplaceIndexerRedirectBounds(t *testing.T) {
	t.Setenv("VECTOR_MARKETPLACE_INDEXER_URL", "https://indexer.invalid")
	for _, tc := range []struct {
		name, location string
		requests       int
	}{
		{"different host", "https://other.invalid/suppliers", 1},
		{"different port", "https://indexer.invalid:8443/suppliers", 1},
		{"different scheme", "http://indexer.invalid/suppliers", 1},
		{"loop", "/suppliers", 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := &provider.Client{HTTP: &http.Client{Transport: marketplaceReadTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > tc.requests {
					t.Fatalf("unexpected redirect request %d: %s", calls, req.URL)
				}
				return &http.Response{StatusCode: http.StatusFound, Body: http.NoBody,
					Header: http.Header{"Location": {tc.location}}}, nil
			})}}
			_, err := FetchSuppliers(t.Context(), c)
			if err == nil || err.Error() != "list suppliers: indexer answered 302" || calls != tc.requests {
				t.Fatalf("redirect requests = %d, error = %v", calls, err)
			}
		})
	}
}

func readTestSpent(spent *bool) string {
	if spent == nil {
		return "null"
	}
	if *spent {
		return "true"
	}
	return "false"
}

func TestMarketplaceReadsManifestCommitment(t *testing.T) {
	file := []byte("{\"name\":\"caf\xe9\xff\"}")
	commitment := fmt.Sprintf("%x", sha256.Sum256(file))
	read := advertRead{Advert: Advert{DetailURI: "https://supplier.example", DetailHash: commitment}}
	for _, tc := range []struct {
		name string
		body []byte
		err  error
		want any
		why  any
	}{
		{"exact bytes", file, nil, true, nil},
		{"same text changed bytes", []byte(`{"name":"caf��"}`), nil, false, nil},
		{"unusable JSON", []byte(`<html>private body</html>`), nil, nil, "its answer is not JSON"},
		{"redirect", nil, outbound.ErrRedirect, nil, "the supplier answered with a redirect, which is not followed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := parseSupplierManifest(200, tc.body, tc.err)
			text, err := renderSupplier(read, nil, manifest)
			if err != nil {
				t.Fatal(err)
			}
			result := marketplaceReadJSON[map[string]any](t, text)
			if result["manifest_hash_matches"] != tc.want || result["manifest_error"] != tc.why || strings.Contains(text, "private body") {
				t.Fatalf("wrong manifest result: %s", text)
			}
			if tc.want != nil && result["manifest"].(map[string]any)["name"] != "caf��" {
				t.Fatalf("supplier JSON was not decoded: %s", text)
			}
		})
	}
}

func TestMarketplaceReadsAdvertAuthor(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	ref := hash + "#9"
	supplier := strings.Repeat("ef", 28)
	body := fmt.Sprintf(`[{"tx_hash":%q,"inputs":[{"payment_addr":{"cred":%q}},{"payment_addr":{"cred":null}}]}]`, strings.ToUpper(hash), strings.ToUpper(supplier))
	c := marketplaceReadClient(t, func(req *http.Request) (int, string) {
		var input struct {
			Hashes []string `json:"_tx_hashes"`
			Inputs bool     `json:"_inputs"`
			Assets bool     `json:"_assets"`
		}
		if req.URL.Path != "/api/v1/tx_info" || json.NewDecoder(req.Body).Decode(&input) != nil || !input.Inputs || !input.Assets || len(input.Hashes) != 1 || input.Hashes[0] != hash {
			t.Fatalf("wrong tx_info proof query: %s %+v", req.URL.Path, input)
		}
		return 200, body
	})
	ctx := context.Background()
	if err := AssertAdvertAuthor(ctx, c, ref, supplier); err != nil {
		t.Fatal(err)
	}
	if err := AssertAdvertAuthor(ctx, c, ref, strings.Repeat("cd", 28)); err == nil || !strings.Contains(err.Error(), "was not created by its supplier key") {
		t.Fatalf("a different key authorized this advert: %v", err)
	}
	body = fmt.Sprintf(`[{"tx_hash":%q}]`, hash)
	if err := AssertAdvertAuthor(ctx, c, ref, supplier); err == nil || !strings.Contains(err.Error(), "response has no inputs") {
		t.Fatalf("a missing input list was used as evidence: %v", err)
	}
}
