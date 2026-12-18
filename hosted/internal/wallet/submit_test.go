package wallet

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

func TestWalletOpsSubmitExactlyOnce(t *testing.T) {
	hash := strings.Repeat("A1", 32)
	for _, tc := range []struct {
		name, response, input, want string
		status                      int
	}{
		{"accepted", fmt.Sprintf(`{"id":%q}`, hash), opsCBOR, "# Transaction Submitted\n\nTransaction Hash: " + hash, 200},
		{"unreadable", `{"hash":"private answer"}`, opsCBOR, "The transaction may or may not have been accepted - check the explorer before retrying.", 200},
		{"redirect", "", opsCBOR, "Submit API request failed (submitTx): 307 Temporary Redirect", 307},
		{"ledgerRefusal", "BadInputsUTxO from koios-private.invalid, details at https://example.invalid/a", opsCBOR, "Transaction submission rejected (400 Bad Request): BadInputsUTxO from [endpoint], details at [endpoint]", 400},
		{"connectionLost", "", opsCBOR, "Submit API request failed (submitTx): network error", -1},
		{"invalidHex", "", opsCBOR + "a", "signedTxCbor is not hex of whole bytes", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.URL.Path != "/submit" || r.Header.Get("Content-Type") != "application/cbor" || hex.EncodeToString(body) != tc.input {
					t.Errorf("unexpected submission: %s %s, %s, %x (%v)", r.Method, r.URL.Path, r.Header.Get("Content-Type"), body, err)
				}
				switch tc.status {
				case 0:
					http.Error(w, "invalid input sent to submit API", 500)
				case -1:
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("could not close loopback connection: %v", err)
						return
					}
					conn.Close()
				case 307:
					http.Redirect(w, r, "/must-not-follow", tc.status)
				default:
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.response)
				}
			})
			c.KoiosURL = "https://koios-private.invalid"
			t.Setenv("VECTOR_SUBMIT_URL", c.OgmiosURL+"/submit")
			got := callOps(t, c, "submit_transaction", fmt.Sprintf(`{"signedTxCbor":%q}`, tc.input))
			count := int32(1)
			if tc.status == 0 {
				count = 0
			}
			if !strings.Contains(got, tc.want) || strings.Contains(got, "private") || strings.Contains(got, c.OgmiosURL) || sends.Load() != count {
				t.Fatalf("unexpected submission outcome (%d requests):\n%s", sends.Load(), got)
			}
		})
	}
}

func TestWalletOpsConfirmationSources(t *testing.T) {
	hash := strings.Repeat("11", 32)
	for _, tc := range []struct {
		name, body, want string
		koios            bool
		status           int
	}{
		{"koios", fmt.Sprintf(`[{"tx_hash":%q,"num_confirmations":1}]`, hash), "# Transaction Confirmed", true, 200},
		{"node", fmt.Sprintf(`{"result":[%s]}`, opsUTxO(hash, 0, `2000000`)), "# Transaction Confirmed", false, 200},
		{"koiosUnavailable", "private gateway error", "Failed to check transaction status: Koios request failed (tx_status): 503 Service Unavailable", true, 503},
		{"koiosMalformed", "<html>private gateway</html>", "Failed to check transaction status: Koios request failed (tx_status): invalid response", true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.koios {
					var input map[string][]string
					if r.URL.Path != "/api/v1/tx_status" || json.NewDecoder(r.Body).Decode(&input) != nil || len(input["_tx_hashes"]) != 1 || input["_tx_hashes"][0] != hash {
						t.Errorf("incorrect status query: %s %+v", r.URL.Path, input)
					}
				} else {
					var input struct {
						Method string `json:"method"`
						Params struct {
							Refs []struct {
								Transaction struct{ ID string } `json:"transaction"`
								Index       *uint32             `json:"index"`
							} `json:"outputReferences"`
						} `json:"params"`
					}
					err := json.NewDecoder(r.Body).Decode(&input)
					refs := input.Params.Refs
					if r.URL.Path != "/" || err != nil || input.Method != "queryLedgerState/utxo" || len(refs) != 1 || refs[0].Transaction.ID != hash || refs[0].Index == nil || *refs[0].Index != 0 {
						t.Errorf("incorrect reference query: %s %+v", r.URL.Path, input)
					}
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			if !tc.koios {
				c.KoiosURL = ""
			}
			got := callOps(t, c, "await_transaction", fmt.Sprintf(`{"txHash":%q,"timeoutSeconds":1}`, hash))
			if !strings.HasPrefix(got, tc.want) || strings.Contains(got, "private") || calls.Load() != 1 {
				t.Fatalf("unexpected confirmation (%d queries):\n%s", calls.Load(), got)
			}
		})
	}
}

func TestWalletOpsConfirmationDoesNotReuseStatusAfterRollback(t *testing.T) {
	hash, other := strings.Repeat("11", 32), strings.Repeat("22", 32)
	var calls atomic.Int32
	c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprintf(w, `[{"tx_hash":%q,"num_confirmations":1}]`, hash)
		case 2:
			io.WriteString(w, `null`)
		case 3:
			fmt.Fprintf(w, `[{"tx_hash":%q,"num_confirmations":0},{"tx_hash":%q,"num_confirmations":2}]`, hash, other)
		case 4:
			fmt.Fprintf(w, `[{"tx_hash":%q,"num_confirmations":3}]`, other)
		default:
			fmt.Fprintf(w, `[{"tx_hash":%q,"num_confirmations":1}]`, hash)
		}
	})
	confirmed, err := waitWalletTx(t.Context(), c, hash, time.Second, time.Millisecond)
	if err != nil || !confirmed {
		t.Fatalf("the first confirmation did not pass: %t, %v", confirmed, err)
	}
	confirmed, err = waitWalletTx(t.Context(), c, hash, time.Second, time.Millisecond)
	if err != nil || !confirmed || calls.Load() != 5 {
		t.Fatalf("the second wait did not check the current transaction (%d calls): %t, %v", calls.Load(), confirmed, err)
	}
}

func TestQueuedConfirmationUsesOriginalDeadline(t *testing.T) {
	ctx, call := observe.New().BeginAt(t.Context(), "vector_await_transaction", time.Now().Add(-301*time.Second))
	defer call.Finish(observe.OK)
	c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("poll issued after the deadline")
		http.Error(w, "unexpected poll", http.StatusServiceUnavailable)
	})
	raw := fmt.Sprintf(`{"txHash":%q,"timeoutSeconds":300}`, strings.Repeat("11", 32))
	result, err := awaitWallet(c, "")(ctx, json.RawMessage(raw))
	if err != nil || !strings.HasPrefix(result, "# Not Confirmed Yet") {
		t.Fatalf("unexpected queued wait result: %q, %v", result, err)
	}
}

func TestWalletOpsWaitBoundsInFlightBody(t *testing.T) {
	hash := strings.Repeat("11", 32)
	done := make(chan struct{})
	c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `[{`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(done)
	})
	stats := observe.New()
	ctx, call := stats.Begin(t.Context(), "vector_await_transaction")
	raw := fmt.Sprintf(`{"txHash":%q,"timeoutSeconds":1}`, hash)
	got, err := awaitWallet(c, explorerURL())(ctx, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	call.Finish(observe.OK)
	var metrics strings.Builder
	stats.Write(&metrics, 0, 0)
	if !strings.Contains(metrics.String(), `vector_mcp_calls_total{family="wait",outcome="ok"} 1`) {
		t.Fatal("normal confirmation expiry counted as an error")
	}
	if limit, pending := ConfirmationQueue(json.RawMessage(raw)); limit != time.Second || got != pending() {
		t.Fatal("queue and in-flight timeouts disagree")
	}
	if !strings.HasPrefix(got, "# Not Confirmed Yet\n\nTransaction "+hash+" did not appear on-chain within 1s.") {
		t.Fatalf("unexpected timeout: %s", got)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the timeout did not cancel the upstream response body")
	}
}
