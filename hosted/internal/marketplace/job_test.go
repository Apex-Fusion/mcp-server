package marketplace

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
)

// The provider and supplier both answer in memory. An identity escrow moves
// from a live Post to a previously spent Submit while the same buyer polls.
func TestHostedJobFlow(t *testing.T) {
	t.Setenv("VECTOR_MARKETPLACE_INDEXER_URL", "https://indexer.invalid")
	postTx, claimTx, submitTx := strings.Repeat("aa", 32), strings.Repeat("bb", 32), strings.Repeat("cc", 32)
	advertTx, decoyTx := strings.Repeat("dd", 32), strings.Repeat("ee", 32)
	postRef, submitRef := postTx+"#0", submitTx+"#0"
	agent := strings.Repeat("af", 32)
	d := &deployment.Deployment{EscrowHash: strings.Repeat("11", 28), AdvertHash: strings.Repeat("22", 28)}
	d.EscrowAddress = escrowFixtureAddress(t, common.AddressTypeScriptNone, d.EscrowHash, "")
	d.AdvertAddress = escrowFixtureAddress(t, common.AddressTypeScriptNone, d.AdvertHash, "")
	buyerKey := strings.Repeat("55", 28)
	buyer := escrowFixtureAddress(t, common.AddressTypeKeyNone, buyerKey, "")
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x81}, ed25519.SeedSize))
	pub := key.Public().(ed25519.PublicKey)
	supplier := common.Blake2b224Hash(pub).String()
	const payload = "cafe\u0301 <tag>\u2028"
	const wire = "[{\"content\":\"café <tag>\u2028\",\"role\":\"user\"}]"
	prompt := fmt.Sprintf("%x", sha256.Sum256([]byte(wire)))
	result := "\n````\n" + strings.Repeat("🌕", 4_001) + "e\u0301"
	canonical := fmt.Sprintf(`{"agent_did":"did:vector:%s","completion_tokens":3,"escrow_ref":"%s","model":"café","prompt_hash":"%s","prompt_tokens":4,"response_hash":"%x","supplier_pkh":"%s","wallclock_ms":5}`,
		agent, postRef, prompt, sha256.Sum256([]byte(result)), supplier)
	signature := hex.EncodeToString(ed25519.Sign(key, []byte(canonical)))
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(`{"receipt":`+canonical+`,"signature":"`+signature+`"}`)))
	const capability = "identity.history.report.v1"
	const endpoint = "https://supplier%2Dapi.invalid/prefix"
	const postedAt, deliverBy = 1_700_000_000_000, 1_700_000_500_000
	advert := Advert{Supplier: supplier, Capability: capability, Model: "café", Endpoint: endpoint + "///", DetailHash: strings.Repeat("33", 32), AgentID: agent, Status: "Active", Price: 200_000, SupplierBond: 1_000_000, BuyerBond: 1_000_000, MaxOutputTokens: 100, MaxProcessingMS: 30_000}
	advertDatum, err := EncodeAdvert(advert)
	if err != nil {
		t.Fatal(err)
	}
	spec := RequestSpecHash(advert)
	escrow := func(state int, submittedAt, commitment data.PlutusData) []byte {
		t.Helper()
		adv := p.Constr(0, p.Bytes(advertTx), p.Int(0))
		b, err := p.Encode(p.Constr(0, p.Bytes(buyerKey), p.Bytes(supplier), adv, p.Bytes(hex.EncodeToString([]byte(capability))), p.Bytes(spec), p.Bytes(prompt),
			p.Int(advert.Price), p.Int(advert.BuyerBond), p.Int(advert.SupplierBond), p.Int(deliverBy), p.Int(postedAt), submittedAt, commitment, p.Constr(uint(state)), p.Bytes(agent), p.Option(nil)))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	openDatum := escrow(escrowOpen, p.Option(nil), p.Option(nil))
	submittedDatum := escrow(escrowSubmitted, p.Option(p.Int(postedAt+1000)), p.Option(p.Bytes(hash)))
	settled, funded, mismatch := false, false, false
	var providerPaths, supplierPaths []string
	c := &provider.Client{KoiosURL: "https://koios.invalid", OgmiosURL: "https://node.invalid/node", HTTP: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	c.HTTP.Transport = escrowFixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
		providerPaths = append(providerPaths, req.URL.Path)
		var response any
		switch req.URL.Path {
		case "/node":
			rows := []any{}
			if !settled {
				rows = append(rows, escrowFixtureNode(postTx, d.EscrowAddress, openDatum, fixtureEscrowValue))
			}
			response = map[string]any{"jsonrpc": "2.0", "result": rows}
		case "/api/v1/credential_utxos":
			response = []any{}
		case "/api/v1/utxo_info", "/api/v1/tx_info":
			defer req.Body.Close()
			var body struct {
				Refs []string `json:"_utxo_refs"`
				Txs  []string `json:"_tx_hashes"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			switch {
			case len(body.Refs) == 1 && body.Refs[0] == postRef:
				response = []any{escrowFixtureRow(postTx, d.EscrowAddress, openDatum, settled)}
			case len(body.Refs) == 1 && body.Refs[0] == advertTx+"#0":
				response = []any{escrowFixtureRow(advertTx, d.AdvertAddress, advertDatum, settled)}
			case len(body.Refs) == 1 && (body.Refs[0] == submitRef || body.Refs[0] == decoyTx+"#0"):
				response = []any{escrowFixtureRow(body.Refs[0][:64], d.EscrowAddress, submittedDatum, true)}
			case len(body.Txs) == 1 && body.Txs[0] == postTx:
				funder := strings.Repeat("88", 28)
				if funded {
					funder = buyerKey
				}
				response = []any{escrowFixtureTx(postTx, strings.Repeat("99", 32), 0, buyer, funder)}
			case len(body.Txs) == 1 && body.Txs[0] == submitTx:
				response = []any{escrowFixtureTx(submitTx, claimTx, 0, d.EscrowAddress, d.EscrowHash)}
			case len(body.Txs) == 1 && body.Txs[0] == claimTx:
				response = []any{escrowFixtureTx(claimTx, postTx, 0, d.EscrowAddress, d.EscrowHash)}
			case len(body.Txs) == 1 && body.Txs[0] == decoyTx:
				response = []any{escrowFixtureTx(decoyTx, claimTx, 0, buyer, buyerKey)}
			default:
				return nil, fmt.Errorf("unexpected Koios request: %+v", body)
			}
		case "/escrows":
			return &http.Response{StatusCode: http.StatusTemporaryRedirect, Body: http.NoBody,
				Header: http.Header{"Location": {"https://INDEXER.invalid:443/history?" + req.URL.RawQuery}}}, nil
		case "/history":
			if req.Method != http.MethodGet || req.URL.Query().Get("buyer") != buyerKey {
				t.Errorf("escrow history query = %s", req.URL.RawQuery)
			}
			row := map[string]any{"utxo_ref": submitRef, "state": "Submitted", "layout": "identity", "agent_id": agent, "advert_ref": advertTx + "#0", "buyer_pkh": buyerKey, "supplier_pkh": supplier, "capability_id": capability, "request_spec_hash": spec, "prompt_hash": prompt, "payment_lovelace": "200000", "supplier_bond_lovelace": "1000000", "buyer_bond_lovelace": "1000000", "posted_at": postedAt, "deliver_by": deliverBy}
			other := map[string]any{}
			for k, v := range row {
				other[k] = v
			}
			other["utxo_ref"], other["posted_at"] = decoyTx+"#0", postedAt+1
			response = []any{row, other, row}
		default:
			return nil, fmt.Errorf("unexpected fixture route %s", req.URL.Path)
		}
		raw, err := json.Marshal(response)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
	handlers := make(map[string]server.Handler)
	jobs := jobService{c: c, d: d, call: func(_ context.Context, method, target string, headers http.Header, body []byte, limit int64, timeout time.Duration) (int, []byte, error) {
		supplierPaths = append(supplierPaths, target)
		if headers.Get("Accept") != "application/json" {
			t.Errorf("supplier accept header = %q", headers.Get("Accept"))
		}
		switch target {
		case endpoint + "/v1/job":
			want := `{"escrow_ref":"` + postRef + `","payload":"[{\"content\":\"café <tag>` + "\u2028" + `\",\"role\":\"user\"}]"}`
			if method != http.MethodPost || string(body) != want || headers.Get("Content-Type") != "application/json" || limit != 1_000_000 || timeout < time.Minute || timeout > 90*time.Second {
				t.Errorf("job POST = %s %s %v %d %s", method, body, headers, limit, timeout)
			}
			return http.StatusAccepted, []byte(`{"job_id":"job_1","status":"accepted"}`), nil
		case endpoint + "/v1/job/job_1":
			if method != http.MethodGet || len(body) != 0 || limit != 1_000_000 || timeout != 20*time.Second {
				t.Error("incorrect job GET")
			}
			echo := postRef
			if mismatch {
				echo = decoyTx + "#0"
			}
			raw, err := json.Marshal(map[string]any{"content": result, "receipt": json.RawMessage(canonical), "receipt_signature": signature, "submitted_ref": strings.ToUpper(submitRef), "escrow_ref": echo})
			return http.StatusOK, raw, err
		case endpoint + "/capability":
			if method != http.MethodGet || len(body) != 0 || limit != 64<<10 || timeout != 20*time.Second {
				t.Error("incorrect supplier key GET")
			}
			return http.StatusOK, fmt.Appendf(nil, `{"pub_key_hex":"%x"}`, pub), nil
		default:
			return 0, nil, fmt.Errorf("unexpected supplier route %s", target)
		}
	}}
	jobs.register(handlers)
	invoke := func(ctx context.Context, name string, args map[string]any) (string, map[string]json.RawMessage) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		text, err := handlers["vector_marketplace_"+name](ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		var details map[string]json.RawMessage
		if _, block, ok := strings.Cut(text, "\n\n```json\n"); ok {
			if err := json.Unmarshal([]byte(strings.TrimSuffix(block, "\n```")), &details); err != nil {
				t.Fatal(err)
			}
		}
		return text, details
	}
	call := func(name string, args map[string]any) (string, map[string]json.RawMessage) {
		t.Helper()
		return invoke(t.Context(), name, args)
	}
	args := map[string]any{"escrow_ref": " " + strings.ToUpper(postTx) + "#00 ", "buyerAddress": buyer, "payload": payload}
	if failed, _ := call("send_job", args); !strings.Contains(failed, "has no input from") || len(supplierPaths) != 0 {
		t.Fatalf("send without buyer funding: %s", failed)
	}
	funded = true
	args["payload"] = "not the committed request"
	if failed, _ := call("send_job", args); !strings.Contains(failed, "does not match the escrow's prompt_hash") || len(supplierPaths) != 0 {
		t.Fatalf("send with wrong payload: %s", failed)
	}
	args["payload"] = payload
	queued, _ := observe.New().BeginAt(t.Context(), "vector_marketplace_send_job", time.Now().Add(-31*time.Second))
	if text, _ := invoke(queued, "send_job", args); !strings.Contains(text, "leaves less than the 60 s") ||
		!strings.Contains(text, "Nothing was sent.") || len(supplierPaths) != 0 {
		t.Fatalf("a job with less than 60 s left was not refused before the POST: %s", text)
	}
	if text, got := call("send_job", args); string(got["job_id"]) != `"job_1"` || len(supplierPaths) != 1 {
		t.Fatalf("job was not sent once: %s", text)
	}
	settled = true
	providerPaths = nil
	pollArgs := map[string]any{"escrow_ref": postRef, "buyerAddress": buyer, "job_id": "job_1"}
	text, got := call("get_job", pollArgs)
	var returned string
	if json.Unmarshal(got["result"], &returned) != nil || returned != result || !strings.Contains(text, "`````\n\n````") || !strings.Contains(text, "first 4,000 of 4,009 characters") || !strings.Contains(text, "Nothing is verified yet") {
		t.Fatalf("poll changed or misrepresented the result (state %s, bytes %d)", got["state"], len(returned))
	}
	if strings.Join(providerPaths, ",") != "/api/v1/utxo_info,/api/v1/tx_info,/api/v1/utxo_info" {
		t.Fatalf("settled poll followed the spend chain: %v", providerPaths)
	}
	mismatch = true
	if _, failed := call("get_job", pollArgs); string(failed["reason"]) != `"escrow_mismatch"` || failed["result"] != nil {
		t.Fatalf("poll presented another escrow's result: %s", failed["state"])
	}
	verifyArgs := map[string]any{"escrow_ref": postRef, "receipt": got["receipt"], "receipt_signature": got["receipt_signature"], "result": got["result"]}
	text, got = call("verify_receipt", verifyArgs)
	if string(got["verified"]) != "true" || string(got["submitted_via"]) != `"indexer"` || string(got["submitted_spent"]) != "true" || !strings.Contains(text, "there is nothing left to accept") {
		t.Fatalf("settled receipt was not verified: %s", text)
	}
	verifyArgs["supplier_pub_key_hex"] = hex.EncodeToString(pub)
	verifyArgs["submitted_ref"] = decoyTx + "#0"
	text, got = call("verify_receipt", verifyArgs)
	if string(got["verdict"]) != `"incomplete"` || !strings.Contains(text, "does not descend from that escrow by the spend chain") {
		t.Fatalf("verification trusted a detached Submitted output: %s", text)
	}
}
