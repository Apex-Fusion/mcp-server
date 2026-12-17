package ledger

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
)

func TestSharedMintBudgetAndExactSeed(t *testing.T) {
	// The two Module-6 token names share one minting purpose. The ledger indexes
	// that purpose by policy rather than token name.
	a, err := common.NewAddress("addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Datum([]byte{0xd8, 0x79, 0x80})
	if err != nil {
		t.Fatal(err)
	}
	var hash common.Blake2b256
	if err = hash.UnmarshalText([]byte(strings.Repeat("ac", 32))); err != nil {
		t.Fatal(err)
	}
	seed := common.Utxo{Id: shelley.ShelleyTransactionInput{TxId: hash, OutputIndex: 256}}
	want := common.Blake2b256Hash(append(append([]byte{0xd8, 0x79, 0x9f, 0x58, 32}, hash.Bytes()...), 0x19, 1, 0, 0xff)).String()
	if got := IdentifierFromSeed(seed); got != want {
		t.Fatalf("seed identifier: %s, want %s", got, want)
	}
	c := &Chain{ctx: t.Context(), Address: a, Wallet: []common.Utxo{}}
	p, err := c.NewTx()
	if err != nil {
		t.Fatal(err)
	}
	policy := strings.Repeat("ac", 28)
	p.Issue(apollo.NewUnit(policy, "70726f705f", 1), s)
	p.Issue(apollo.NewUnit(policy, "706163745f", 1), s)
	// Distinct redeemers under the same policy cannot produce two independent witnesses.
	p.Issue(apollo.NewUnit(policy, "01", 1), common.Datum{Data: plutus.Constr(1)})
	if _, err := Finish(p, 0); err == nil || err.Error() != "conflicting redeemers for one minting policy" {
		t.Fatalf("conflicting mint: %v", err)
	}
}

func TestNodeBudgetIsBoundToTheEvaluatedBody(t *testing.T) {
	// Check that the node-decision path exposes the evaluated draft, not a
	// different transaction reconstructed after an evaluation error.
	var sent struct {
		Params struct{ Transaction struct{ CBOR string } }
	}
	captured := make(chan string, 1)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		captured <- sent.Params.Transaction.CBOR
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"code":3010,"message":"Script failure","data":[{"error":{"code":3012}}]}}`))
	}))
	defer node.Close()
	c := Chain{Node: &provider.Client{OgmiosURL: node.URL, HTTP: node.Client()}, ctx: t.Context(), UseNodeEvaluation: true}
	_, err := c.EvaluateTx([]byte{0x84, 0xa0, 0xa0, 0xf5, 0xf6}, nil)
	var refused *EvaluationError
	var verdict *provider.RPCError
	if !errors.As(err, &refused) || !errors.As(err, &verdict) || verdict.Code != 3010 || hex.EncodeToString(refused.Draft) != <-captured {
		t.Fatalf("lost evaluation evidence: %v", err)
	}
}
