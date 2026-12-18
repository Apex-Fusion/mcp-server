package wallet

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const opsAddress = "addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y"
const opsCBOR = "84a1021b0020000000000001a0f5f6"

func opsLoopback(t *testing.T, handle http.HandlerFunc) *provider.Client {
	t.Helper()
	h := httptest.NewServer(handle)
	t.Cleanup(h.Close)
	return &provider.Client{HTTP: h.Client(), OgmiosURL: h.URL, KoiosURL: h.URL}
}

func callOps(t *testing.T, c *provider.Client, name, args string) string {
	t.Helper()
	tools := make(map[string]server.Handler)
	RegisterOps(tools, c, nil)
	got, err := tools["vector_"+name](t.Context(), json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func opsUTxO(hash string, index uint32, value string) string {
	return fmt.Sprintf(`{"transaction":{"id":%q},"index":%d,"address":%q,"value":%s}`, hash, index, opsAddress, value)
}

func TestWalletOpsExactBalance(t *testing.T) {
	hash := strings.Repeat("aa", 32)
	policy := strings.Repeat("bb", 28)
	c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Method string `json:"method"`
			Params struct {
				Addresses []string `json:"addresses"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.Method != "queryLedgerState/utxo" || len(input.Params.Addresses) != 1 || input.Params.Addresses[0] != opsAddress {
			t.Errorf("incorrect balance query: %+v", input)
		}
		fmt.Fprintf(w, `{"result":[%s,%s]}`,
			opsUTxO(hash, 0, fmt.Sprintf(`{"ada":{"lovelace":18446744073709551615},%q:{"41504558":9007199254740993,"":2,"ffff":4,"ff":3}}`, policy)),
			opsUTxO(hash, 1, fmt.Sprintf(`{"ada":{"lovelace":18446744073709551615},%q:{"41504558":"7"}}`, policy)))
	})
	got := callOps(t, c, "get_balance", fmt.Sprintf(`{"address":%q}`, opsAddress))
	want := "AP3X Balance: 36893488147419.103230 AP3X\nUTxO Count: 2\n\nToken Holdings (4):\n9007199254741000 APEX (Policy: bbbbbbbb...)\n4 �� (Policy: bbbbbbbb...)\n3 � (Policy: bbbbbbbb...)\n2 " + policy + " (Policy: bbbbbbbb...)"
	if !strings.Contains(got, want) {
		t.Fatalf("unexpected balance:\n%s", got)
	}
}

func TestWalletOpsHistoryPage(t *testing.T) {
	first, next := strings.Repeat("11", 32), strings.Repeat("22", 32)
	for _, tc := range []struct {
		name, detail, want string
		failHistory        bool
	}{
		{"detail", fmt.Sprintf(`[{"tx_hash":%q,"block_height":10,"tx_timestamp":2,"fee":"9007199254740993"}]`, next), "Block: 10 | Time: 1970-01-01T00:00:02.000Z | Fee: 9007199254.740993 AP3X", false},
		{"detailUnavailable", "", "Block: 9 | Time: 1970-01-01T00:00:01.000Z | Fee: 0.000000 AP3X", false},
		{"missingAfterReorg", "[]", "No transactions found for " + opsAddress, false},
		{"historyUnavailable", "", "Failed to get transaction history: Koios request failed (address_txs): 503 Service Unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var detailCalls atomic.Int32
			var addrCalls atomic.Int32
			c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/address_txs":
					addrCalls.Add(1)
					var input struct {
						Addresses []string `json:"_addresses"`
						After     *uint64  `json:"_after_block_height"`
					}
					if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Addresses) != 1 || input.Addresses[0] != opsAddress || input.After == nil || *input.After != 0 {
						t.Errorf("incorrect history query: %+v", input)
					}
					if tc.failHistory {
						http.Error(w, "private history failure", 503)
						return
					}
					fmt.Fprintf(w, `[{"tx_hash":%q},{"tx_hash":%q,"block_height":9,"block_time":1}]`, first, next)
				case "/api/v1/tx_info":
					detailCalls.Add(1)
					var input map[string][]string
					if json.NewDecoder(r.Body).Decode(&input) != nil || len(input["_tx_hashes"]) != 1 || input["_tx_hashes"][0] != next {
						t.Errorf("incorrect detail query: %+v", input)
					}
					if tc.detail == "" {
						http.Error(w, "private details failure", 503)
						return
					}
					io.WriteString(w, tc.detail)
				default:
					t.Errorf("unexpected history request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			got := callOps(t, c, "get_transaction_history", fmt.Sprintf(`{"address":%q,"offset":1,"limit":1}`, opsAddress))
			wantDetailCalls := int32(1)
			if tc.failHistory {
				wantDetailCalls = 0
			}
			if !strings.Contains(got, tc.want) || strings.Contains(got, first) || strings.Contains(got, "private") || addrCalls.Load() != 1 || detailCalls.Load() != wantDetailCalls {
				t.Fatalf("unexpected history (address calls %d, detail calls %d):\n%s", addrCalls.Load(), detailCalls.Load(), got)
			}
		})
	}
}

func TestWalletOpsDryRun(t *testing.T) {
	embeddedDeep := "84a10207a10481d8185841" + strings.Repeat("81", 64) + "00f5f6"
	for _, tc := range []struct {
		name, cbor, response, want string
		status                     int
		accepted                   bool
	}{
		{"evaluation", opsCBOR, `{"result":[{"budget":{"memory":10,"cpu":20}},{"budget":{"memory":5,"cpu":6}}]}`, "Execution Units: Memory 15, CPU 26", 200, true},
		{"refusal", opsCBOR, `{"error":{"code":3010,"message":"Validator refused"}}`, "Evaluation failed: Ogmios request failed (evaluateTransaction): 400 Bad Request", 400, false},
		{"noList", opsCBOR, `{"result":null}`, "Evaluation failed: Ogmios request failed (evaluateTransaction): the node gave no list", 200, false},
		{"invalid", "84a10205a0f5", "", "does not decode as a transaction", 0, false},
		{"depth", embeddedDeep, "", "txCbor is nested deeper than 64 levels. It cannot be evaluated.", 0, false},
		{"size", strings.Repeat("00", walletTxMaxBytes+1), "", "txCbor is longer than 32768 hex characters", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var input struct {
					Method string `json:"method"`
					Params struct {
						Transaction struct{ CBOR string } `json:"transaction"`
					} `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&input) != nil || input.Method != "evaluateTransaction" || input.Params.Transaction.CBOR != tc.cbor {
					t.Errorf("incorrect evaluation query: %+v", input)
				}
				if tc.status == 0 {
					http.Error(w, "must fail before network access", 500)
					return
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.response)
			})
			got := callOps(t, c, "dry_run", fmt.Sprintf(`{"txCbor":%q}`, tc.cbor))
			if !strings.Contains(got, tc.want) {
				t.Fatalf("unexpected dry run: %s", got)
			}
			if tc.status == 0 {
				if calls.Load() != 0 || strings.Contains(got, "Estimated Fee:") {
					t.Fatalf("bad input reached the node or yielded a fee: %s", got)
				}
				return
			}
			valid := "Yes"
			if !tc.accepted {
				valid = "No"
			}
			if calls.Load() != 1 || !strings.Contains(got, "Valid: "+valid+"\nEstimated Fee: 9007199254.740993 AP3X (9007199254740993 lovelace)") {
				t.Fatalf("fee or result did not match the evaluated input: %s", got)
			}
		})
	}
}

func TestWalletOpsDryRunOfOutputsKeepsBuiltFee(t *testing.T) {
	hash := strings.Repeat("11", 32)
	const params = `{"result":{
		"minFeeCoefficient":45,"minFeeConstant":156253,"maxTransactionSize":16384,"maxValueSize":5000,
		"stakeCredentialDeposit":500000000,"stakePoolDeposit":5000000000000,
		"scriptExecutionPrices":{"memory":"577/10000","cpu":"721/10000000"},
		"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},
		"minUtxoDepositCoefficient":4310,"collateralPercentage":150,"maxCollateralInputs":3,
		"plutusCostModels":{"plutus:v3":[-900]},"version":{"major":10}}}`
	var evaluations atomic.Int32
	c := opsLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("could not read loopback RPC request: %v", err)
		}
		switch input.Method {
		case "queryLedgerState/protocolParameters":
			io.WriteString(w, params)
		case "queryLedgerState/utxo":
			fmt.Fprintf(w, `{"result":[%s]}`, opsUTxO(hash, 0, `20000000`))
		case "evaluateTransaction":
			evaluations.Add(1)
			w.WriteHeader(503)
			io.WriteString(w, "unavailable")
		default:
			t.Errorf("unexpected request during dry run: %s", input.Method)
			http.NotFound(w, r)
		}
	})
	addr, err := common.NewAddress(opsAddress)
	if err != nil {
		t.Fatal(err)
	}
	addrBytes, err := addr.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf(`{"changeAddress":"%x","outputs":[{"address":%q,"lovelace":2000000}]}`, addrBytes, opsAddress)
	got := callOps(t, c, "dry_run", args)
	builders := make(map[string]server.Handler)
	RegisterBuilds(builders, c, nil)
	built, err := builders["vector_build_transaction"](t.Context(), json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	_, feeLine, ok := strings.Cut(built, "**Fee:** ")
	fee, _, _ := strings.Cut(feeLine, " AP3X")
	if !ok || fee == "" || fee == "0.000000" || !strings.Contains(got, "Valid: Yes\nEstimated Fee: "+fee+" AP3X") ||
		!strings.Contains(got, "Fee estimate is from transaction building.") || evaluations.Load() != 1 {
		t.Fatalf("dry run did not keep the built fee:\n%s\nBuilder result:\n%s", got, built)
	}
}
