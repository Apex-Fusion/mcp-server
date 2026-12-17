package agents

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

func TestAgentNetworkReads(t *testing.T) {
	id := strings.Repeat("ab", 32)
	did := "did:vector:" + id
	legacyName := strings.Repeat("cd", 32)
	scannedName := strings.Repeat("ef", 32)
	legacy := legacyDIDPrefix + deployment.LegacyRegistryPolicyID + ":"
	txID := strings.Repeat("cc", 32)
	listedKey := "#" + strings.Repeat("bb", 28)
	indirect := fmt.Sprintf(`{
  "didDocument": null,
  "didResolutionMetadata": {},
  "didDocumentMetadata": {
    "canonicalId": %q, "deactivated": true,
    "vectorOrigin": "legacy", "versionId": "3",
    "vectorStatus": {"status":"active", "effective": "inactive", "effectiveReason": "ancestor revoked"},
    "vectorKeys": [{"id": %q, "type": "Ed25519", "purposes": ["authentication"]}],
    "vectorProfile": {"name": "Indirect agent", "description": "Read `+"```"+` scans", "createdAt": "2026-11-03T16:08:19Z"}
  }
}`, did, listedKey)
	const noRecord = `{"didDocument":null,"didResolutionMetadata":{"error":{"type":"https://www.w3.org/ns/did#NOT_FOUND","title":"No record"}},"didDocumentMetadata":{}}`
	datumText := func(s string) plutus.Data { return plutus.Bytes(hex.EncodeToString([]byte(s))) }
	legacyDatum := func(name string) string {
		raw, err := plutus.Encode(plutus.Constr(0,
			plutus.Constr(0, plutus.Bytes(strings.Repeat("aa", 28))), datumText(name), datumText("Stored on the legacy registry"),
			plutus.List(datumText("testing")), datumText("custom"), datumText(""), plutus.Int(1_750_000_000_000)))
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(raw)
	}
	koiosDatum, nodeDatum := legacyDatum("Koios agent"), legacyDatum("Scanned agent")
	row := func(ref, agentID, supplier, capability, price string) map[string]any {
		return map[string]any{"utxo_ref": ref, "agent_id": agentID, "supplier_pkh": supplier, "capability_id": capability,
			"model": "custom", "status": "free", "advert_status": "Active", "endpoint_url": "https://agent.example/v1/jobs",
			"max_output_tokens": 200, "max_processing_ms": 62_000, "price_lovelace": price,
			"supplier_bond_lovelace": "3", "buyer_bond_lovelace": "4", "advertised_at": 1, "created_slot": 1}
	}
	firstRef, secondRef, legacyRef := txID+"#1", txID+"#2", txID+"#3"
	supplier1, supplier2, supplier3 := strings.Repeat("11", 28), strings.Repeat("22", 28), strings.Repeat("33", 28)
	rows := []map[string]any{
		row(secondRef, id, supplier2, "ocr.page.extract.v1", "9"),
		row(legacyRef, "BAD_ID", supplier3, "llm.chat.v1", "2"),
		row(firstRef, id, supplier1, "llm.chat.v1", "1"),
	}

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/gateway/1.0/identifiers/"):
			if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/did-resolution" || r.Header.Get("User-Agent") != "vector-mcp-builder" {
				t.Errorf("wrong gateway request: %s %v", r.Method, r.Header)
			}
			switch r.URL.Path {
			case "/gateway/1.0/identifiers/" + did:
				if r.URL.RawQuery != "" && r.URL.RawQuery != "versionTime=2026-11-04T00%3A00%3A00Z" {
					t.Errorf("wrong resolution options: %s", r.URL.RawQuery)
				}
				w.WriteHeader(http.StatusGone)
				_, _ = io.WriteString(w, indirect)
			case "/gateway/1.0/identifiers/did:vector:x/../healthz?a=b#c":
				if r.RequestURI != "/gateway/1.0/identifiers/did:vector:x%2F..%2Fhealthz%3Fa%3Db%23c?versionId=" {
					t.Errorf("DID did not stay in one segment: %s", r.RequestURI)
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, noRecord)
			default:
				t.Errorf("unexpected gateway path: %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.URL.Path == "/koios/api/v1/asset_utxos":
			var query struct {
				Assets [][]string `json:"_asset_list"`
			}
			if err := json.NewDecoder(r.Body).Decode(&query); err != nil || len(query.Assets) != 1 || len(query.Assets[0]) != 2 || query.Assets[0][0] != deployment.LegacyRegistryPolicyID {
				t.Errorf("wrong NFT lookup: %+v (%v)", query, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			name := query.Assets[0][1]
			if name == legacyName {
				_, _ = fmt.Fprintf(w, `[{"tx_hash":%q,"tx_index":1,"inline_datum":{"bytes":%q},"asset_list":[{"policy_id":%q,"asset_name":%q,"quantity":"1"}]}]`, txID, koiosDatum, deployment.LegacyRegistryPolicyID, name)
			} else {
				_, _ = io.WriteString(w, `[]`)
			}
		case r.URL.Path == "/ogmios":
			var query struct {
				Method string `json:"method"`
				Params struct {
					Addresses []string `json:"addresses"`
				} `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query.Method != "queryLedgerState/utxo" || len(query.Params.Addresses) != 1 || query.Params.Addresses[0] != LegacyRegistryAddress() {
				t.Errorf("wrong registry scan: %+v (%v)", query, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","result":[{"transaction":{"id":%q},"index":2,"address":%q,"value":{"ada":{"lovelace":10000000},%q:{%q:1}},"datum":%q}]}`, txID, LegacyRegistryAddress(), deployment.LegacyRegistryPolicyID, scannedName, nodeDatum)
		case r.URL.Path == "/indexer/suppliers":
			_ = json.NewEncoder(w).Encode(rows)
		default:
			t.Errorf("unexpected service path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()
	t.Setenv("VECTOR_IDENTITY_GATEWAY_URL", fixture.URL+"/gateway//")
	t.Setenv("VECTOR_MARKETPLACE_INDEXER_URL", fixture.URL+"/indexer//")
	c := &provider.Client{HTTP: fixture.Client(), OgmiosURL: fixture.URL + "/ogmios", KoiosURL: fixture.URL + "/koios"}
	tools := map[string]server.Handler{}
	Register(tools, c, nil)
	call := func(t *testing.T, name, args string) string {
		t.Helper()
		text, err := tools[name](t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	contains := func(t *testing.T, text string, want ...string) {
		t.Helper()
		for _, snippet := range want {
			if !strings.Contains(text, snippet) {
				t.Fatalf("response lacks %q:\n%s", snippet, text)
			}
		}
	}
	decode := func(t *testing.T, text string, dest any) {
		t.Helper()
		_, block, ok := strings.Cut(text, "\n\n```json\n")
		if !ok {
			t.Fatalf("response lacks its JSON block:\n%s", text)
		}
		if err := json.Unmarshal([]byte(strings.TrimSuffix(block, "\n```")), dest); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("resolution preserves the gateway answer", func(t *testing.T) {
		text := call(t, "vector_resolve_did", fmt.Sprintf(`{"did":%q,"versionTime":"2026-11-04T00:00:00Z"}`, did))
		contains(t, text, "**HTTP status:** 410 (deactivated; effective status inactive (ancestor revoked))", "````json\n"+indirect+"\n````")
		text = call(t, "vector_resolve_did", `{"did":"did:vector:x/../healthz?a=b#c","versionId":""}`)
		contains(t, text, "**HTTP status:** 404 (NOT_FOUND: No record)", noRecord)
	})
	t.Run("deactivated profile keeps indirect status and listed keys", func(t *testing.T) {
		text := call(t, "vector_get_agent_profile", fmt.Sprintf(`{"agent_id":%q}`, did))
		contains(t, text, "**Effective status:** inactive (ancestor revoked) - the DID is deactivated",
			"**Name:** Indirect agent", "**Registered:** (not given)", "**Record created_at:** 2026-11-03T16:08:19Z", "**Record output:** (not given)")
		var fields struct {
			DID          string          `json:"did"`
			Keys         []profileKey    `json:"keys"`
			RecordOutput json.RawMessage `json:"record_output"`
		}
		decode(t, text, &fields)
		if fields.DID != did || len(fields.Keys) != 1 || fields.Keys[0].ID != listedKey || fields.Keys[0].PublicKeyMultibase != nil || string(fields.RecordOutput) != "null" {
			t.Fatalf("wrong deactivated profile: %+v", fields)
		}
	})
	t.Run("legacy output is read by NFT or registry scan", func(t *testing.T) {
		for _, test := range []struct{ asset, name, ref string }{{legacyName, "Koios agent", firstRef}, {scannedName, "Scanned agent", secondRef}} {
			text := call(t, "vector_get_agent_profile", fmt.Sprintf(`{"agent_id":%q}`, legacy+test.asset))
			contains(t, text, "**DID:** "+legacy+test.asset, "**Name:** "+test.name, "**Registry UTxO:** "+test.ref,
				"**Endpoint:** (not specified)", "**Registered:** 2025-06-15T15:06:40.000Z")
		}
	})
	t.Run("discovery limits groups, not their adverts", func(t *testing.T) {
		text := call(t, "vector_discover_agents", `{"limit":1}`)
		contains(t, text, "Found **1** agent among", "**Capabilities:** llm.chat.v1, ocr.page.extract.v1", "**Endpoint:** agent.example")
		var found []discoveredAgent
		decode(t, text, &found)
		if len(found) != 1 || found[0].DID == nil || *found[0].DID != did || len(found[0].Adverts) != 2 || found[0].Adverts[0].Ref != firstRef || found[0].Adverts[1].Ref != secondRef {
			t.Fatalf("wrong discovery groups: %+v", found)
		}
		text = call(t, "vector_discover_agents", `{"capability":"CHAT"}`)
		contains(t, text, `Found **2** agents with a capability matching "CHAT"`, "No DID (legacy advert of key "+supplier3+")")
		decode(t, text, &found)
		if len(found) != 2 || len(found[0].Adverts) != 1 || found[1].DID != nil || found[1].AgentID != nil {
			t.Fatalf("wrong filtered discovery groups: %+v", found)
		}
	})
}
