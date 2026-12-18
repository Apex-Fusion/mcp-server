package delegation

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type confirmationRoundTrip func(*http.Request) (*http.Response, error)

func (f confirmationRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadConfirmationsPreservesKoiosFailureContract(t *testing.T) {
	tx := common.Blake2b256{0x12}
	chain := []Entry{{ID: "fixture", UTxO: common.Utxo{Id: shelley.ShelleyTransactionInput{TxId: tx, OutputIndex: 2}}}}
	for _, tc := range []struct {
		name, route, want string
		status            int
		limit             int64
	}{
		{"tip unavailable", "tip", "Koios tip answered 500", http.StatusInternalServerError, -1},
		{"output unavailable", "utxo_info", "Koios utxo_info answered 500", http.StatusInternalServerError, -1},
		{"tip oversized", "tip", "Koios tip: the answer is over the 16777216 byte limit", http.StatusOK, provider.KoiosAnswerBytes + 1},
		{"output oversized", "utxo_info", "Koios utxo_info: the answer is over the 16777216 byte limit", http.StatusOK, provider.KoiosAnswerBytes + 1},
		{"output at limit", "utxo_info", "", http.StatusOK, provider.KoiosAnswerBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &provider.Client{KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: confirmationRoundTrip(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					defer req.Body.Close()
				}
				route := strings.TrimPrefix(req.URL.Path, "/api/v1/")
				var body string
				switch route {
				case "tip":
					body = `[{"block_height":100}]`
				case "utxo_info":
					body = fmt.Sprintf(`[{"tx_hash":%q,"tx_index":2,"block_height":90}]`, tx.String())
				default:
					t.Fatalf("unexpected Koios route %q", route)
				}
				res := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
				if route == tc.route {
					res.StatusCode = tc.status
					res.ContentLength = tc.limit
				}
				return res, nil
			})}}
			got, err := readConfirmations(t.Context(), c, chain)
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Fatalf("confirmation error = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil || got.TipHeight != 100 || len(got.Links) != 1 || got.Links[0].Confirmations == nil || *got.Links[0].Confirmations != 10 {
				t.Fatalf("confirmations at the byte limit = %+v, %v", got, err)
			}
		})
	}
}
