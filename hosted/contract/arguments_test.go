package contract_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	buyerAddress = "addr1vyqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqkdl5mw"
	payloadToken = `"  {\"msg\": \"cafe\u0301\/<& \uD800 \u2028\"}\r\n"`
	payloadBytes = "  {\"msg\": \"cafe\u0301/<& \xed\xa0\x80 \u2028\"}\r\n"
)

func toolArguments(t *testing.T, name string) (*contract.Arguments, json.RawMessage) {
	t.Helper()
	var tools map[string]struct {
		Input json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(contract.ToolSchemas, &tools); err != nil {
		t.Fatal(err)
	}
	schema := tools[name].Input
	rules, err := contract.Compile(schema)
	if err != nil {
		t.Fatal(err)
	}
	return rules, schema
}

// The server is keyless. No tool may ask its caller for key material.
func TestNoToolTakesKeyMaterial(t *testing.T) {
	words := regexp.MustCompile(`(?i)mnemonic|bip-?39|(seed|recovery)[ _-]?(phrase|words)|(private|secret|signing)[ _-]?key`)
	if found := words.Find(contract.ToolSchemas); found != nil {
		t.Fatalf("a tool names key material: %s", found)
	}
}

func TestMarketplacePayloadBytes(t *testing.T) {
	base := `{"changeAddress":"` + buyerAddress + `", "advert_ref":"` + strings.Repeat("a1", 32) + `#0", "payload":` + payloadToken
	post, _ := toolArguments(t, "vector_build_marketplace_post_escrow")
	pay, _ := toolArguments(t, "vector_build_vault_pay")
	for _, tc := range []struct {
		name, tool, raw   string
		rules             *contract.Arguments
		deadline, minutes int64
		unchanged         bool
	}{
		{"Post with whole deadline", "vector_build_marketplace_post_escrow", base + `, "deliver_by_ms":1700000000000}`, post, 1_700_000_000_000, 0, true},
		{"Post with exponent", "vector_build_marketplace_post_escrow", base + `, "deliver_by_ms":1.7E12}`, post, 1_700_000_000_000, 0, false},
		{"Vault Pay with decimal minutes", "vector_build_vault_pay", base + `, "vault_ref":"` + strings.Repeat("b2", 32) + `#1", "valid_minutes":30.0}`, pay, 0, 30, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.rules.Parse(tc.tool, json.RawMessage(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if tc.unchanged && string(raw) != tc.raw {
				t.Fatalf("unchanged arguments were rewritten: %s", raw)
			}
			var got struct {
				Payload  json.RawMessage `json:"payload"`
				Deadline int64           `json:"deliver_by_ms"`
				Minutes  int64           `json:"valid_minutes"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if string(got.Payload) != payloadToken || got.Deadline != tc.deadline || got.Minutes != tc.minutes {
				t.Fatalf("wrong build arguments: %s", raw)
			}
			var payload marketplace.Payload
			if err := json.Unmarshal(got.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if string(payload) != payloadBytes {
				t.Fatalf("payload bytes = %q, want %q", payload, payloadBytes)
			}
		})
	}
}

func TestSendOriginalThroughSDK(t *testing.T) {
	const name = "vector_marketplace_send_job"
	rules, schema := toolArguments(t, name)
	args := `{"escrow_ref": "` + strings.Repeat("b3", 32) + `#0", "buyerAddress": "` + buyerAddress + `", "payload": ` + payloadToken + `}`
	s := mcp.NewServer(&mcp.Implementation{Name: "vector-mcp-server", Version: "test"}, nil)
	s.AddTool(&mcp.Tool{Name: name, InputSchema: schema}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if string(req.Params.Arguments) != args {
			return nil, fmt.Errorf("SDK changed the Send arguments: %s", req.Params.Arguments)
		}
		raw, err := rules.Parse(name, req.Params.Arguments)
		if err != nil {
			return nil, err
		}
		var input struct {
			Payload marketplace.Payload `json:"payload"`
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: marketplace.PromptHash(string(input.Payload))}}}, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	var response struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatalf("Send response HTTP %d: %s", res.Code, res.Body.String())
	}
	content := response.Result.Content
	if res.Code != http.StatusOK || len(content) != 1 || content[0].Text != marketplace.PromptHash(payloadBytes) {
		t.Fatalf("Send did not match the original prompt hash: %s", res.Body.String())
	}
}

func TestNestedArguments(t *testing.T) {
	const name = "vector_build_identity_update"
	rules, _ := toolArguments(t, name)
	const organisationToken = `"r\uD800\/<&"`
	first := `{"role":"Provider","signer":"` + strings.Repeat("ab", 28) + `","organisation":` + organisationToken + `,"debug":{"ignored":[1,"}"]},"not_after":1.7e12}`
	second := `{ "role":"Provider", "signer":"` + strings.Repeat("cd", 28) + `", "not_after":null }`
	input := `{"changeAddress":"` + buyerAddress + `","did":"did:vector:` + strings.Repeat("c1", 32) + `","change_parties":[` + first + `,` + second + `]}`
	raw, err := rules.Parse(name, json.RawMessage(input))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Parties []json.RawMessage `json:"change_parties"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Parties) != 2 || string(got.Parties[1]) != second {
		t.Fatalf("unchanged array item was rewritten: %s", raw)
	}
	var party struct {
		Organisation json.RawMessage `json:"organisation"`
		NotAfter     int64           `json:"not_after"`
		Debug        json.RawMessage `json:"debug"`
	}
	if err := json.Unmarshal(got.Parties[0], &party); err != nil {
		t.Fatal(err)
	}
	if string(party.Organisation) != organisationToken || party.NotAfter != 1_700_000_000_000 || party.Debug != nil {
		t.Fatalf("wrong arguments after nested validation: %s", got.Parties[0])
	}
}
