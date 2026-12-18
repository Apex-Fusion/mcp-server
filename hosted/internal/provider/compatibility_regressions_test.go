package provider

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

func TestUTxOsKeepLegacyAmountsAndNativeScriptOutputs(t *testing.T) {
	id, policy := strings.Repeat("ab", 32), strings.Repeat("b1", 28)
	key := strings.Repeat("f0", 28)
	const timelock = "83030182820403820514" // One of [after slot 3, before slot 20].
	timelockBytes, err := hex.DecodeString(timelock)
	if err != nil {
		t.Fatal(err)
	}
	hash := common.Blake2b224Hash(append([]byte{0}, timelockBytes...)).String()
	const noncanonical = "8218041803" // [4, 3], using nonminimal integer encodings.
	body := fmt.Sprintf(`{"result":[
		{"txId":%q,"outputIndex":0,"output":{"address":%q,"amount":{"coins":"4000000","assets":{}}}},
		{"txId":%q,"outputIndex":1,"output":{"address":%q,"amount":{"coins":"2000000","assets":{%q:"9007199254740993"}},"script":{"native":{"type":"sig","keyHash":%q}}}},
		{"transaction":{"id":%q},"index":2,"address":%q,"value":{"ada":{"lovelace":3000000}},"script":{"language":"native","hash":%q,"json":{"clause":"some","atLeast":1,"from":[{"clause":"after","slot":3},{"clause":"before","slot":20}]}}},
		{"transaction":{"id":%q},"index":3,"address":%q,"value":{"ada":{"lovelace":7000000}},"script":{"language":"native","cbor":%q}}]}`,
		id, fixtureAddress, id, fixtureAddress, policy+".41504558", key, id, fixtureAddress, hash, id, fixtureAddress, noncanonical)

	rows, err := fixtureClient(body).UTxOs(t.Context(), fixtureAddress)
	if err != nil || len(rows) != 4 {
		t.Fatalf("UTxOs: %d outputs, %v", len(rows), err)
	}
	var lovelace uint64
	for _, row := range rows {
		lovelace += row.Output.Amount().Uint64()
	}
	if lovelace != 16_000_000 || rows[0].Output.Assets() != nil || rows[0].Output.Amount().Uint64() != 4_000_000 {
		t.Fatalf("balance = %d; plain legacy output = %v", lovelace, rows[0].Output)
	}
	var p common.Blake2b224
	if err := p.UnmarshalText([]byte(policy)); err != nil {
		t.Fatal(err)
	}
	assets := rows[1].Output.Assets()
	if assets == nil {
		t.Fatal("legacy output lost its named asset")
	}
	if qty := assets.Asset(p, []byte("APEX")); qty == nil || qty.String() != "9007199254740993" {
		t.Fatalf("legacy asset quantity = %v", qty)
	}
	for i, want := range []string{"8200581c" + key, timelock, noncanonical} {
		row := rows[i+1]
		ref := row.Output.ScriptRef()
		if ref == nil || hex.EncodeToString(ref.RawScriptBytes()) != want || UnverifiedScriptBytes(row) != (i == 0) {
			t.Fatalf("output %d: reference = %v, want %s; unverified = %t", i+1, ref, want, UnverifiedScriptBytes(row))
		}
	}
}

func TestKoiosFailureKeepsStatusSeparateFromTheReply(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"status", "private gateway error", "Koios utxo_info answered 502", http.StatusBadGateway},
		{"malformed", "private gateway error", "Koios utxo_info: response was not valid JSON", http.StatusOK},
		{"object", `{"internal":"private"}`, "Koios utxo_info: Koios returned a non-list response", http.StatusOK},
		{"null", `null`, "Koios utxo_info: Koios returned a non-list response", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				return reply(tc.status, tc.body), nil
			})}}
			const route = "utxo_info"
			var rows []json.RawMessage
			err := c.Koios(t.Context(), route, map[string]any{}, &rows)
			if err == nil || KoiosFailure(route, err) != tc.want || strings.Contains(err.Error(), "private") {
				t.Fatalf("provider error = %v; list error = %q, want %q", err, KoiosFailure(route, err), tc.want)
			}
			var status *HTTPStatusError
			if tc.status != http.StatusOK {
				if !errors.As(err, &status) || status.StatusCode != tc.status || err.Error() != "Koios utxo_info: 502 Bad Gateway" {
					t.Fatalf("service status = %v", err)
				}
			} else if errors.As(err, &status) {
				t.Fatalf("body failure became an HTTP status: %v", err)
			}
		})
	}
}

type countedKoiosBody struct {
	io.Reader
	bytesRead int
}

func (r *countedKoiosBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytesRead += n
	return n, err
}

func (*countedKoiosBody) Close() error { return nil }

func TestKoiosReplyLimitChecksHeaderAndStream(t *testing.T) {
	for _, tc := range []struct {
		name, body  string
		limit, read int
		declared    int
		rejected    bool
	}{
		{"declared", `[]`, KoiosAnswerBytes, 0, KoiosAnswerBytes + 1, true},
		{"stream", `[{}] `, 4, 5, -1, true},
		{"at limit", `[{}]`, 4, 4, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countedKoiosBody{Reader: strings.NewReader(tc.body)}
			c := &Client{KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				res := &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: -1}
				if tc.declared >= 0 {
					res.Header = http.Header{"Content-Length": {strconv.Itoa(tc.declared)}}
				}
				return res, nil
			})}}
			const route = "credential_utxos"
			var rows []json.RawMessage
			err := c.KoiosLimited(t.Context(), route+"?offset=0", map[string]any{}, &rows, tc.limit)
			if tc.rejected {
				want := fmt.Sprintf("Koios %s: the answer is over the %d byte limit", route, tc.limit)
				if KoiosFailure(route, err) != want {
					t.Fatalf("list error = %q, want %q", KoiosFailure(route, err), want)
				}
			} else if err != nil || len(rows) != 1 {
				t.Fatalf("reply at limit: rows = %v, err = %v", rows, err)
			}
			if body.bytesRead != tc.read {
				t.Fatalf("read %d body bytes, want %d", body.bytesRead, tc.read)
			}
		})
	}
}

func TestRewardAccountInfoFailureKeepsServiceContract(t *testing.T) {
	c := &Client{OgmiosURL: "https://node.invalid", KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		if req.URL.Host == "node.invalid" {
			return reply(http.StatusOK, `{"result":[]}`), nil
		}
		return reply(http.StatusServiceUnavailable, "private gateway error"), nil
	})}}
	addr, err := common.NewAddressFromParts(common.AddressTypeNoneKey, common.AddressNetworkMainnet, nil, make([]byte, common.AddressHashSize))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Reward(t.Context(), addr.String())
	var status *HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusServiceUnavailable || err.Error() != "Koios request failed (account_info): 503 Service Unavailable" {
		t.Fatalf("reward read = %v", err)
	}
}

func TestProviderReportsSubmitLossButNotLedgerRefusalAsFailure(t *testing.T) {
	t.Setenv("VECTOR_SUBMIT_URL", "https://submit.invalid/api/submit/tx")
	stats := observe.New()
	for _, tc := range []struct {
		status int
		cause  error
		want   string
	}{
		{0, io.ErrUnexpectedEOF, "Submit API request failed (submitTx): network error"},
		{http.StatusServiceUnavailable, nil, "Transaction submission rejected (503 Service Unavailable): BadInputsUTxO"},
		{http.StatusBadRequest, nil, "Transaction submission rejected (400 Bad Request): BadInputsUTxO"},
	} {
		c := &Client{HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			if tc.cause != nil {
				return nil, tc.cause
			}
			return reply(tc.status, "BadInputsUTxO"), nil
		})}}
		ctx, call := stats.Begin(t.Context(), "vector_submit_transaction")
		_, err := c.Submit(ctx, []byte{0x80})
		call.Finish(observe.OK) // The tool can turn the failure into a text reply.
		if err == nil || err.Error() != tc.want {
			t.Fatalf("submit = %v, want %q", err, tc.want)
		}
	}
	var metrics strings.Builder
	stats.Write(&metrics, 0, 0)
	for outcome, count := range map[string]int{"error": 2, "refusal": 1} {
		want := fmt.Sprintf("vector_mcp_calls_total{family=\"submit\",outcome=%q} %d\n", outcome, count)
		if !strings.Contains(metrics.String(), want) {
			t.Fatalf("missing metric line %s", want)
		}
	}
}
