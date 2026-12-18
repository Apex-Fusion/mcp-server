package provider

import (
	"context"
	"errors"
	"fmt"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"net/http"
	"strings"
	"testing"
)

func TestEvaluationRefusalKeepsOnlyBoundedVerdict(t *testing.T) {
	for _, code := range []int{200, 400} {
		for _, size := range []int{10, 33000, 131073} {
			c := fixtureClient("")
			c.KoiosURL = "https://index.invalid"
			c.HTTP.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
				return reply(code, fmt.Sprintf(`{"error":{"code":3010,"message":"fail from node.invalid wss://node.invalid/hidden-path","data":[{"error":{"code":3012,"message":"%s https://test.invalid/job ws://test.invalid/hidden-path"},"index.invalid":"node.invalid"}]}}`, strings.Repeat("x", size))), nil
			})
			_, err := c.Evaluate(context.Background(), []byte{0x80})
			var e *RPCError
			if !errors.As(err, &e) || e.Code != 3010 || e.Method != "evaluateTransaction" || e.DataTruncated != (size == 33000) || e.DataDropped != (size > 131072) ||
				strings.Contains(e.Error()+e.RPCMessage+e.Data, ".invalid") || strings.Contains(e.RPCMessage+e.Data, "hidden-path") || size == 10 && !strings.Contains(e.Data, "3012") {
				t.Fatalf("HTTP %d size %d: missing or unsafe evaluation verdict", code, size)
			}
		}
	}
}
func TestRewardBalanceIsNeverInferredFromMissingData(t *testing.T) {
	addr, err := common.NewAddressFromParts(common.AddressTypeNoneScript, 1, nil, make([]byte, 28))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		summary, rows string
		want          int64
		absent        bool
	}{
		{`[{"credential":"` + addr.StakeKeyHash().String() + `","rewards":{"ada":{"lovelace":7}}}]`, "", 7, false},
		{`[]`, `[{"stake_address":"` + addr.String() + `","status":"registered","rewards_available":"0"}]`, 0, false},
		{`[]`, `[]`, 0, true},
	} {
		c := &Client{OgmiosURL: "https://node.invalid", KoiosURL: "https://index.invalid", HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "node.invalid" {
				return reply(200, `{"result":`+tc.summary+`}`), nil
			}
			if tc.rows == "" {
				t.Fatal("unexpected fallback when node gave the balance")
			}
			return reply(200, tc.rows), nil
		})}}
		n, err := c.Reward(t.Context(), addr.String())
		if n != tc.want || tc.absent && !errors.Is(err, ErrUnregistered) || !tc.absent && err != nil {
			t.Fatalf("got %d, %v", n, err)
		}
	}
}
