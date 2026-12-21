package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
	"github.com/btcsuite/btcd/btcutil/bech32"
)

func TestResolveUsesPaymentNotStake(t *testing.T) {
	spend := tx.Input{Hash: strings.Repeat("ab", 32), Index: 1}
	script := tx.Input{Hash: strings.Repeat("cd", 32), Index: 2}
	own := testAddress(t, 0x61, nil)
	otherStake := testAddress(t, 0x01, bytes.Repeat([]byte{0xbb}, 28))
	scriptAddress := testAddress(t, 0x71, nil)
	result := rpcResult(utxoRow(strings.ToUpper(spend.Hash), spend.Index, otherStake, "9.0"),
		utxoRow(script.Hash, script.Index, scriptAddress, "80"))
	var want any
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"queryLedgerState/utxo","params":{"outputReferences":[{"transaction":{"id":%q},"index":1},{"transaction":{"id":%q},"index":2}]},"id":null}`, spend.Hash, script.Hash)), &want)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || !reflect.DeepEqual(got, want) {
			t.Error("Ogmios must receive only the distinct output references")
			http.Error(w, "invalid query", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(result)
	}))
	defer server.Close()

	transaction := tx.Transaction{
		Fee:              2,
		Inputs:           []tx.Input{spend, script},
		Collateral:       []tx.Input{spend},
		Outputs:          []tx.Output{{Address: own, Lovelace: 5}, {Address: scriptAddress, Lovelace: 82}},
		CollateralReturn: &tx.Output{Address: own, Lovelace: 6},
	}
	resolved := Resolve(context.Background(), server.URL, &transaction)
	limit := big.NewInt(4)
	d := Evaluate(&transaction, own, strings.Repeat("a1", 28), Limits{PerTx: limit, Daily: limit}, new(big.Int), resolved)
	if d.Rule != "own-inputs" || d.Outflow.Cmp(limit) != 0 || d.Reason != "" {
		t.Fatalf("unexpected decision: %+v", d)
	}
}

func TestReadOutputsRejectsUnsafeResponses(t *testing.T) {
	input := tx.Input{Hash: strings.Repeat("ab", 32), Index: 1}
	wanted := map[tx.Input]struct{}{input: {}}
	pointer := testAddress(t, 0x41, []byte{0x81, 0, 0, 1})
	row := utxoRow(input.Hash, input.Index, pointer, "42")
	outputs, err := readOutputs(rpcResult(row), wanted)
	if err != nil || outputs[input] != (resolvedOutput{paymentKeyHash: strings.Repeat("a1", 28), lovelace: 42}) {
		t.Fatalf("valid pointer lookup failed: %v, %v", outputs, err)
	}
	for _, test := range []struct {
		name string
		rows []string
	}{
		{"duplicate reference", []string{row, row}},
		{"reference not requested", []string{row, utxoRow(strings.Repeat("de", 32), input.Index, pointer, "1")}},
		{"out of safe integer range", []string{utxoRow(input.Hash, input.Index, pointer, "9007199254740992")}},
		{"fraction rounded to a whole number", []string{utxoRow(input.Hash, input.Index, pointer, "9007199254740991.1")}},
		{"ambiguous amount field", []string{utxoRow(input.Hash, input.Index, pointer, `42,"lovelace":9`)}},
		{"truncated pointer payload", []string{utxoRow(input.Hash, input.Index, testAddress(t, 0x41, []byte{0x81, 0, 0}), "42")}},
		{"reward address in payment HRP", []string{utxoRow(input.Hash, input.Index, testAddress(t, 0xe1, nil), "42")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := readOutputs(rpcResult(test.rows...), wanted); err == nil {
				t.Fatal("accepted an unsafe resolution")
			}
		})
	}
}

func TestResolveDoesNotFollowRedirects(t *testing.T) {
	const token = "private-test-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			t.Error("followed a redirect")
			return
		}
		w.Header().Set("Location", "/elsewhere?token="+token)
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	defer server.Close()

	tr := tx.Transaction{Inputs: []tx.Input{{Hash: strings.Repeat("ab", 32)}}}
	resolution := Resolve(context.Background(), server.URL+"/rpc?token="+token, &tr)
	if resolution.resolved || !strings.Contains(resolution.why, "HTTP 307") ||
		strings.Contains(resolution.why, token) || strings.Contains(resolution.why, server.URL) {
		t.Fatalf("unsafe redirect result: %+v", resolution)
	}
}

func TestReadAnswerCapsStream(t *testing.T) {
	body := bytes.Repeat([]byte{' '}, maxAnswerBytes+1)
	copy(body, rpcResult())
	res := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(bytes.NewReader(body))}
	if _, err := readAnswer(res); err == nil || !strings.Contains(err.Error(), "over 4194304 bytes") {
		t.Fatalf("oversize stream: %v", err)
	}
}

func testAddress(t *testing.T, header byte, stake []byte) string {
	t.Helper()
	payload := append([]byte{header}, bytes.Repeat([]byte{0xa1}, 28)...)
	address, err := bech32.EncodeFromBase256("addr", append(payload, stake...))
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func rpcResult(rows ...string) []byte {
	return []byte(`{"jsonrpc":"2.0","method":"queryLedgerState/utxo","id":null,"result":[` + strings.Join(rows, ",") + `]}`)
}

func utxoRow(hash string, index uint64, address, lovelace string) string {
	return fmt.Sprintf(`{"transaction":{"id":%q},"index":%d,"address":%q,"value":{"ada":{"lovelace":%s}}}`, hash, index, address, lovelace)
}
