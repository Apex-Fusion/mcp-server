package provider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const fixtureAddress = "addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y"

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func fixtureClient(body string) *Client {
	return &Client{
		OgmiosURL: "https://node.invalid",
		HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return reply(http.StatusOK, body), nil
		})},
	}
}

func TestByRefKeepsAssetsDatumAndScriptBytes(t *testing.T) {
	// The output and reference-script shapes come from the TS provider fixtures.
	// Extend them with an empty token name, a large quantity and a non-canonical datum.
	id, policy := strings.Repeat("ab", 32), strings.Repeat("cd", 28)
	const inline = "d8799f01ff"
	const script = "450101002499"
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":null,"result":[{
		"transaction":{"id":%q},"index":3,"address":%q,
		"value":{"ada":{"lovelace":5000000},%q:{"74657374":9007199254740993,"":"7"}},
		"datum":%q,"script":{"language":"plutus:v3","cbor":%q}}]}`, id, fixtureAddress, policy, inline, script)
	c := &Client{
		OgmiosURL: "https://node.invalid",
		HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			var args struct {
				Method string `json:"method"`
				Params struct {
					Refs []struct {
						Transaction struct {
							ID string `json:"id"`
						} `json:"transaction"`
						Index int `json:"index"`
					} `json:"outputReferences"`
				} `json:"params"`
			}
			if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
				return nil, err
			}
			refs := args.Params.Refs
			if args.Method != "queryLedgerState/utxo" || len(refs) != 1 || refs[0].Transaction.ID != id || refs[0].Index != 3 {
				return reply(http.StatusBadRequest, "{}"), nil
			}
			return reply(http.StatusOK, body), nil
		})},
	}
	rows, err := c.ByRef(context.Background(), []string{id + "#3"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("ByRef: %v, %d outputs", err, len(rows))
	}
	r := rows[0]
	if r.Id.String() != id+"#3" || r.Output.Address().String() != fixtureAddress || r.Output.Amount().Uint64() != 5000000 {
		t.Fatalf("wrong ledger output: %v", r)
	}
	var p common.Blake2b224
	if err := p.UnmarshalText([]byte(policy)); err != nil {
		t.Fatal(err)
	}
	assets := r.Output.Assets()
	if assets == nil || assets.Asset(p, []byte("test")).Cmp(big.NewInt(9007199254740993)) != 0 || assets.Asset(p, nil).Cmp(big.NewInt(7)) != 0 {
		t.Fatalf("wrong native assets: %v", assets)
	}
	datum := r.Output.Datum()
	if datum == nil || hex.EncodeToString(datum.Cbor()) != inline {
		t.Fatalf("changed inline datum: %v", datum)
	}
	ref, ok := r.Output.ScriptRef().(common.PlutusV3Script)
	if !ok || hex.EncodeToString(ref.RawScriptBytes()) != script {
		t.Fatalf("changed Plutus V3 reference: %x", ref)
	}
}

func TestUTxOsWithholdOnlyUnreadableDatum(t *testing.T) {
	id, hash := strings.Repeat("ab", 32), strings.Repeat("ef", 32)
	atLimit := strings.Repeat("81", 64) + "00"
	overLimit := "81" + atLimit
	body := fmt.Sprintf(`{"result":[
		{"transaction":{"id":%q},"index":0,"address":%q,"value":{"ada":{"lovelace":2000000}},"datum":{"bytes":%q}},
		{"transaction":{"id":%q},"index":1,"address":%q,"value":{"ada":{"lovelace":3000000}},"datum":{"value":%q}},
		{"txId":%q,"outputIndex":2,"output":{"address":%q,"amount":{"coins":"4000000"},"datum":{"hash":%q}}}]}`,
		id, fixtureAddress, atLimit, id, fixtureAddress, overLimit, id, fixtureAddress, hash)
	rows, err := fixtureClient(body).UTxOs(context.Background(), fixtureAddress)
	if err != nil || len(rows) != 3 {
		t.Fatalf("UTxOs: %v, %d outputs", err, len(rows))
	}
	if datum := rows[0].Output.Datum(); datum == nil || hex.EncodeToString(datum.Cbor()) != atLimit {
		t.Fatalf("datum at the depth limit was not kept: %v", datum)
	}
	if rows[1].Output.Datum() != nil || rows[1].Output.Amount().Uint64() != 3000000 {
		t.Fatalf("output with unreadable datum was not preserved: %v", rows[1])
	}
	if h := rows[2].Output.DatumHash(); h == nil || h.String() != hash || rows[2].Output.Datum() != nil {
		t.Fatalf("hash-only datum changed: %v", rows[2])
	}
}

func TestUTxOsDistinguishMissingListsFromNoOutputs(t *testing.T) {
	for _, body := range []string{`{}`, `{"result":null}`, `{"result":{}}`, `{"error":{"code":-32603}}`} {
		if rows, err := fixtureClient(body).UTxOs(context.Background(), fixtureAddress); err == nil {
			t.Fatalf("read %s as a successful UTxO list: %v", body, rows)
		}
	}
	if rows, err := fixtureClient(`{"result":[]}`).UTxOs(context.Background(), fixtureAddress); err != nil || len(rows) != 0 {
		t.Fatalf("empty list: %v, %v", rows, err)
	}
}

func TestProviderKeepsNetworkErrorWithoutURL(t *testing.T) {
	c := &Client{
		OgmiosURL: "https://node.invalid/?key=private",
		HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})},
	}
	_, err := c.UTxOs(context.Background(), fixtureAddress)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "node.invalid") {
		t.Fatalf("unexpected network error: %v", err)
	}
}

func TestProtocolParametersDecodeConwayPrices(t *testing.T) {
	// Ogmios field names match ogmiosParameters() in the TS builder fixture.
	body := `{"result":{
		"minFeeCoefficient":45,"minFeeConstant":{"ada":{"lovelace":156253}},
		"maxTransactionSize":{"bytes":16384},"maxValueSize":{"bytes":5000},
		"stakeCredentialDeposit":{"ada":{"lovelace":500000000}},"stakePoolDeposit":5000000000000,
		"scriptExecutionPrices":{"memory":"577/10000","cpu":0.0000721},
		"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},
		"minUtxoDepositCoefficient":4310,"collateralPercentage":150,"maxCollateralInputs":3,
		"minFeeReferenceScripts":{"base":15.625,"range":25600,"multiplier":"6/5"},
		"plutusCostModels":{"plutus:v1":[197209],"plutus:v2":[205665],"plutus:v3":[-900]},
		"version":{"major":10,"minor":0}}}`
	p, err := fixtureClient(body).Parameters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.MinFeeConstant != 156253 || p.MaxTxExSteps != "10000000000" || p.PriceMem != 0.0577 || p.PriceStep != 0.0000721 ||
		p.PoolDeposits != "5000000000000" || p.ProtocolMajorVersion != 10 || p.RefScriptFeePerByteRational().Cmp(big.NewRat(125, 8)) != 0 ||
		p.RefScriptMultiplierRational().Cmp(big.NewRat(6, 5)) != 0 || p.RefScriptSizeIncrement() != 25600 {
		t.Fatalf("unexpected protocol parameters: %+v", p)
	}
	for key, first := range map[string]int64{"PlutusV1": 197209, "PlutusV2": 205665, "PlutusV3": -900} {
		if model := p.CostModels[key]; len(model) != 1 || model[0] != first {
			t.Fatalf("unexpected %s cost model: %v", key, model)
		}
	}
}

func TestEvaluateMapsBudgetAndRefusesIncompleteReply(t *testing.T) {
	body := `{"result":[{"validator":{"index":0,"purpose":"spend"},"budget":{"memory":1200,"cpu":3400000}},
		{"validator":{"index":1,"purpose":"mint"},"budget":{"memory":5,"cpu":6}}]}`
	units, err := fixtureClient(body).Evaluate(context.Background(), []byte{0x84, 0xa0})
	if err != nil {
		t.Fatal(err)
	}
	spend, mint := units[common.RedeemerKey{Tag: common.RedeemerTagSpend}], units[common.RedeemerKey{Tag: common.RedeemerTagMint, Index: 1}]
	if len(units) != 2 || spend.Memory != 1200 || spend.Steps != 3400000 || mint.Memory != 5 || mint.Steps != 6 {
		t.Fatalf("unexpected execution budgets: %v", units)
	}
	const noCPU = `{"result":[{"validator":{"index":0,"purpose":"spend"},"budget":{"memory":1200}}]}`
	if _, err := fixtureClient(noCPU).Evaluate(context.Background(), []byte{0x84, 0xa0}); err == nil {
		t.Fatal("evaluation accepted a result with no CPU budget")
	}
}

func TestKoiosRetainsPagingWithBothBasePaths(t *testing.T) {
	for _, base := range []string{"https://index.invalid/prefix", "https://index.invalid/prefix/api/v1/"} {
		c := &Client{
			KoiosURL: base,
			HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				if req.Method != http.MethodPost || req.URL.Path != "/prefix/api/v1/credential_utxos" || req.URL.Query().Get("offset") != "1" {
					return reply(http.StatusBadRequest, "{}"), nil
				}
				return reply(http.StatusOK, `[{"tx_index":1,"inline_datum":{"bytes":"d87980"}}]`), nil
			})},
		}
		var result []struct {
			Index int `json:"tx_index"`
			Datum struct {
				Bytes string `json:"bytes"`
			} `json:"inline_datum"`
		}
		err := c.Koios(context.Background(), "credential_utxos?offset=1", map[string]bool{"_extended": true}, &result)
		if err != nil || len(result) != 1 || result[0].Index != 1 || result[0].Datum.Bytes != "d87980" {
			t.Fatalf("Koios with %s: %v, %v", base, result, err)
		}
	}
}

func TestSystemStartKeepsMilliseconds(t *testing.T) {
	got, err := fixtureClient(`{"result":"2025-08-29T16:40:00.923Z"}`).SystemStart(context.Background())
	if err != nil || got != 1756485600923 {
		t.Fatalf("SystemStart: got %d, %v", got, err)
	}
}
