package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	fixtureAt     = "2026-11-03T15:56:00Z"
	fixtureStart  = "2025-08-29T16:40:00Z"
	fixtureHeight = 9_548_458
	// RFC 8032 section 7.1, test 2. The message is the single byte 0x72.
	fixtureKey       = "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c"
	fixtureSignature = "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da" +
		"085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00"
	fixtureHash      = "977efb35ab621d39dbeb7274ec7795a34708ff4d25a01a1df04c1f27"
	fixtureMultibase = "z6MkiaMbhXHNA4eJVCCj8dbzKzTgYDKf6crKgHVHid1F1WCT"
	otherMultibase   = "z6MkwSD8dBdqcXQzKJZQFPy2hh2izzxskndKCjdmC2dBpfME"
)

var fixtureDID = "did:vector:" + strings.Repeat("c1", 32)
var fixtureNow = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

type signatureFixture struct {
	args          map[string]any
	answer        agents.GatewayAnswer
	method, state map[string]any
	nodeHeight    any
	tipAge        time.Duration
	depth         int
	repeatMember  bool
}

func fixture() signatureFixture {
	method := map[string]any{
		"id": fixtureDID + "#" + fixtureHash, "controller": fixtureDID, "type": "Multikey", "publicKeyMultibase": fixtureMultibase,
	}
	state := map[string]any{"status": "active", "effective": "active"}
	return signatureFixture{
		args: map[string]any{"did": fixtureDID, "at": fixtureAt, "message": "r", "key": fixtureHash, "signature_hex": fixtureSignature},
		answer: agents.GatewayAnswer{Status: 200, Result: agents.ResolutionResult{
			Document: map[string]any{
				"id": fixtureDID, "verificationMethod": []any{method},
				"authentication": []any{fixtureDID + "#" + fixtureHash}, "assertionMethod": []any{"#" + fixtureHash},
			},
			ResolutionMetadata: map[string]any{},
			DocumentMetadata: map[string]any{
				"versionId": "5", "created": "2026-11-03T15:37:54Z", "updated": "2026-11-03T15:53:53Z",
				"nextVersionId": "6", "nextUpdate": "2026-11-03T15:56:44Z",
				"vectorStatus": state, "vectorCurrent": map[string]any{"effective": "active"},
				"vectorLedger": map[string]any{"blockHeight": float64(9_184_115), "confirmations": float64(fixtureHeight - 9_184_115)},
			},
		}},
		method: method, state: state, nodeHeight: fixtureHeight, tipAge: 5 * time.Second,
	}
}

func (f *signatureFixture) gatewayAnswer(t *testing.T) agents.GatewayAnswer {
	t.Helper()
	res := f.answer.Result
	if f.depth != 0 {
		res.DocumentMetadata["extra"] = json.RawMessage(strings.Repeat("[", f.depth) + "0" + strings.Repeat("]", f.depth))
	}
	body := string(marshalFixture(t, map[string]any{
		"didDocument": res.Document, "didResolutionMetadata": res.ResolutionMetadata, "didDocumentMetadata": res.DocumentMetadata,
	}))
	if f.repeatMember {
		body = strings.Replace(body, `"vectorStatus":{"effective":"active"`, `"vectorStatus":{"effective":"revoked","\u0065ffective":"active"`, 1)
	}
	answer := f.answer
	answer.Body = body
	return answer
}

type nodeTransport func(*http.Request) (*http.Response, error)

func (f nodeTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fixtureNode(height any, age time.Duration, reads *atomic.Int32) *provider.Client {
	start, _ := timeOf(fixtureStart)
	slot := (fixtureNow.Add(-age).UnixMilli() - start) / 1000
	return &provider.Client{OgmiosURL: "https://ogmios.invalid", HTTP: &http.Client{Transport: nodeTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		reads.Add(1)
		var call struct{ Method string }
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		var value any
		switch call.Method {
		case "queryNetwork/blockHeight":
			value = height
		case "queryNetwork/tip":
			value = map[string]any{"slot": slot, "id": strings.Repeat("ee", 32)}
		case "queryNetwork/startTime":
			value = fixtureStart
		default:
			return nil, fmt.Errorf("unexpected node read: %s", call.Method)
		}
		body, err := json.Marshal(map[string]any{"result": value})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, err
	})}}
}

func marshalFixture(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func resultJSON(t *testing.T, text string, into any) {
	t.Helper()
	_, rest, ok := strings.Cut(text, "\n```json\n")
	if !ok || !strings.HasSuffix(rest, "\n```") {
		t.Fatalf("missing answer JSON: %s", text)
	}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(rest, "\n```")), into); err != nil {
		t.Fatal(err)
	}
}

func TestSignatureAt(t *testing.T) {
	for _, tc := range []struct {
		name, verdict, reason string
		change                func(*signatureFixture)
	}{
		{"public RFC signature", "valid", "", func(f *signatureFixture) {
			f.nodeHeight, f.tipAge, f.depth = fixtureHeight+30, 600*time.Second, 62
		}},
		{"public key authentication with hex message", "valid", "", func(f *signatureFixture) {
			f.args["key"], f.args["purpose"], f.args["message_hex"] = strings.ToUpper(fixtureKey), "authentication", "72"
			delete(f.args, "message")
		}},
		{"version zero uses created", "valid", "", func(f *signatureFixture) {
			f.args["key"] = fixtureDID + "#" + fixtureHash
			meta := f.answer.Result.DocumentMetadata
			meta["versionId"] = "0"
			delete(meta, "updated")
			delete(meta, "nextVersionId")
			delete(meta, "nextUpdate")
		}},
		{"same second as update", "invalid", "ambiguous_second", func(f *signatureFixture) { f.args["at"] = f.answer.Result.DocumentMetadata["nextUpdate"] }},
		{"same second as invalidation", "invalid", "invalid_from", func(f *signatureFixture) { f.state["invalidFrom"] = fixtureAt }},
		{"later version time missing", "not_checked", "next_update_missing", func(f *signatureFixture) { delete(f.answer.Result.DocumentMetadata, "nextUpdate") }},
		{"bad signature wins over unknown window", "invalid", "signature_mismatch", func(f *signatureFixture) {
			delete(f.answer.Result.DocumentMetadata, "nextUpdate")
			f.args["message"] = "s"
		}},
		{"not listed for assertion", "invalid", "purpose_missing", func(f *signatureFixture) {
			f.answer.Result.Document["assertionMethod"] = []any{f.method}
		}},
		{"another controller", "not_checked", "answer_unreadable", func(f *signatureFixture) { f.method["controller"] = "did:example:other" }},
		{"different listed public key", "invalid", "key_differs", func(f *signatureFixture) {
			f.args["key"], f.method["publicKeyMultibase"] = fixtureKey, otherMultibase
		}},
		{"public key does not hash to method ID", "not_checked", "answer_unreadable", func(f *signatureFixture) { f.method["publicKeyMultibase"] = otherMultibase }},
		{"unsupported key type", "not_checked", "key_type_unsupported", func(f *signatureFixture) {
			f.method["publicKeyMultibase"] = "zDnaepsL7AXenJkVYdkh5KuKsSU7Ykh7kyXaLLU7auN9FWSiZ" // P-256 base point.
		}},
		{"small-order key", "invalid", "signature_mismatch", func(f *signatureFixture) {
			const hash = "d47251952352a00fafe800a5222a0fa11f37f2e5b4beda8e86bf6b3d"
			f.args["key"] = hash
			f.args["signature_hex"] = "58" + strings.Repeat("66", 31) + "01" + strings.Repeat("00", 31)
			f.method["id"], f.method["publicKeyMultibase"] = fixtureDID+"#"+hash, "z6MkeXATEjyXENzBXBxgC5EHk2JE5aqd7qMGGtDpLUH1e2Sj"
			f.answer.Result.Document["assertionMethod"] = []any{"#" + hash}
		}},
		{"invisible text is not active", "invalid", "status_not_active", func(f *signatureFixture) { f.state["effective"] = "ac\u200btive" }},
		{"duplicate escaped member", "not_checked", "answer_unreadable", func(f *signatureFixture) { f.repeatMember = true }},
		{"answer too deep", "not_checked", "answer_unreadable", func(f *signatureFixture) { f.depth = 63 }},
		{"no confirmed version", "invalid", "did_not_found", func(f *signatureFixture) {
			f.answer.Status, f.answer.Result.Document = 404, nil
			f.answer.Result.ResolutionMetadata["error"] = map[string]any{"type": "https://www.w3.org/ns/did#NOT_FOUND"}
		}},
		{"HTTP error without a decision", "not_checked", "gateway_error", func(f *signatureFixture) {
			f.answer.Status = 500
			f.answer.Result.ResolutionMetadata["error"] = false
		}},
		{"gateway too far behind", "not_checked", "gateway_behind", func(f *signatureFixture) { f.nodeHeight = fixtureHeight + 31 }},
		{"node tip too old", "not_checked", "tip_stale", func(f *signatureFixture) { f.tipAge = 601 * time.Second }},
		{"node tip not readable", "not_checked", "tip_unreadable", func(f *signatureFixture) { f.nodeHeight = "origin" }},
		{"too recent by chain clock", "not_checked", "too_recent", func(f *signatureFixture) { f.args["at"] = fixtureNow.Add(-10 * time.Minute).Format(utcSeconds) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture()
			tc.change(&f)
			answer := f.gatewayAnswer(t)
			var reads atomic.Int32
			resolve := func(_ context.Context, did string, opts agents.ResolutionOptions) (agents.GatewayAnswer, error) {
				if did != fixtureDID || opts.VersionTime == nil || *opts.VersionTime != f.args["at"] || opts.VersionID != nil {
					return agents.GatewayAnswer{}, errors.New("the requested historical DID version is wrong")
				}
				return answer, nil
			}
			call := handler(fixtureNode(f.nodeHeight, f.tipAge, &reads), resolve, func() time.Time { return fixtureNow })
			text, err := call(t.Context(), marshalFixture(t, f.args))
			if err != nil {
				t.Fatal(err)
			}
			var got result
			resultJSON(t, text, &got)
			if !got.Asked || got.Verdict != tc.verdict || or(got.Reason, "") != tc.reason || got.Valid != (tc.verdict == "valid") {
				t.Fatalf("wrong decision: %s", text)
			}
			if got.Valid {
				if got.Message.SHA256 != "454349e422f05297191ead13e21d3db520e5abef52055e4964b82fb213f593a1" || or(got.Key.PublicKey, "") != fixtureKey || len(got.ListedKeys) != 1 || !got.ListedKeys[0].Given {
					t.Fatalf("wrong message or key facts: %s", text)
				}
				if got.Checks[signatureCheck].Result != "pass" || !strings.Contains(text, "**Status in that version:** active\n") || !strings.Contains(text, timeClaimNote) {
					t.Fatalf("missing signature or status evidence: %s", text)
				}
			}
		})
	}
}

func TestCurrentRevocationDoesNotChangeHistoricalVerdict(t *testing.T) {
	for _, detailsAvailable := range []bool{true, false} {
		f := fixture()
		f.answer.Status = 410
		f.answer.Result.DocumentMetadata["deactivated"] = true
		f.answer.Result.DocumentMetadata["vectorCurrent"] = map[string]any{"effective": "revoked"}
		f.state["invalidFrom"] = "2026-11-03T15:56:01Z"
		answer := f.gatewayAnswer(t)
		var reads atomic.Int32
		calls := 0
		resolve := func(_ context.Context, _ string, opts agents.ResolutionOptions) (agents.GatewayAnswer, error) {
			calls++
			if opts.VersionTime != nil && *opts.VersionTime == fixtureAt {
				return answer, nil
			}
			if !detailsAvailable {
				return agents.GatewayAnswer{}, errors.New("cannot read the current version")
			}
			return agents.GatewayAnswer{Status: 410, Result: agents.ResolutionResult{DocumentMetadata: map[string]any{
				"vectorStatus": map[string]any{"status": "revoked", "effective": "revoked", "reason": "keyCompromise", "at": "2026-11-03T15:56:44Z"},
			}}}, nil
		}
		call := handler(fixtureNode(f.nodeHeight, f.tipAge, &reads), resolve, func() time.Time { return fixtureNow })
		text, err := call(t.Context(), marshalFixture(t, f.args))
		if err != nil {
			t.Fatal(err)
		}
		var got result
		resultJSON(t, text, &got)
		if !got.Valid || calls != 2 || !got.Now.Deactivated || or(got.Now.InvalidFrom, "") != f.state["invalidFrom"] {
			t.Fatalf("wrong verdict or current facts: %s", text)
		}
		if detailsAvailable && (got.Now.DetailsRead != "second_read" || got.Now.Details == nil || or(got.Now.Details.Reason, "") != "keyCompromise") {
			t.Fatalf("missing current revocation details: %s", text)
		}
		if !detailsAvailable && (got.Now.DetailsRead != "not_available" || got.Now.Details != nil) {
			t.Fatalf("missing failed current read notice: %s", text)
		}
	}
}

func TestRefusalsDoNotReadNodeOrGateway(t *testing.T) {
	const tool = "vector_verify_signature_at"
	var tools map[string]struct {
		Input json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(contract.ToolSchemas, &tools); err != nil {
		t.Fatal(err)
	}
	rules, err := contract.Compile(tools[tool].Input)
	if err != nil {
		t.Fatal(err)
	}
	var nodeReads atomic.Int32
	gatewayReads := 0
	resolve := func(context.Context, string, agents.ResolutionOptions) (agents.GatewayAnswer, error) {
		gatewayReads++
		return agents.GatewayAnswer{}, errors.New("unexpected gateway read")
	}
	call := handler(fixtureNode(fixtureHeight, 0, &nodeReads), resolve, func() time.Time { return fixtureNow })
	for _, tc := range []struct {
		field          string
		value          any
		reason, detail string
	}{
		{"message_hex", "72", "input_refused", "give message or message_hex, not both"},
		{"message", "", "input_refused", "the message is empty"},
		{"message", strings.Repeat("é", 8193), "input_refused", "the message is over 16384 bytes"},
		{"message", json.RawMessage(`"r\ud800"`), "input_refused", "the text is not valid Unicode"},
		{"key", "did:vector:" + strings.Repeat("a2", 32) + "#" + fixtureHash, "input_refused", "names another DID"},
		{"at", "2026-02-30T00:00:00Z", "input_refused", "expected a real date and time"},
		{"at", "2026-11-20T11:50:01Z", "too_recent", "less than 10 minutes before now"},
		{"at", "2026-11-20T12:00:01Z", "too_recent", "The time is in the future"},
	} {
		args := fixture().args
		args[tc.field] = tc.value
		args["extra"] = "not part of the input schema"
		raw, err := rules.Parse(tool, marshalFixture(t, args))
		if err != nil {
			t.Fatal(err)
		}
		text, err := call(t.Context(), raw)
		if err != nil {
			t.Fatal(err)
		}
		var got result
		resultJSON(t, text, &got)
		if got.Asked || got.Valid || or(got.Reason, "") != tc.reason || !strings.Contains(text, tc.detail) {
			t.Fatalf("wrong refusal for %s: %s", tc.field, text)
		}
	}
	if nodeReads.Load() != 0 || gatewayReads != 0 {
		t.Fatalf("refused input read the node %d times and the gateway %d times", nodeReads.Load(), gatewayReads)
	}
}
