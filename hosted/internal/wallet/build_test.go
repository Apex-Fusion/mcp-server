package wallet

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

// From packages/builder/test/fixtures/fixture-provider.ts and its protocol
// parameters fixture. The values below are the Ogmios form of that fixture.
const (
	fixtureWallet    = "addr1qylasu4y34ccwt8hv55tkswa9fthtck9xtppvc4y03kwhaztd0jlxdzk72zj8mgy6x4269v9gytkgffh3k8d3l8987yqu5c35z"
	fixtureRecipient = "addr1wx434t2jc3m5uhdf7tq05xjdqu3q5z7a2lhrmn5mapsd43srh7ll8"
	fixtureWalletTx  = "e17a2ebab8eae3850f959290041b3bef3f3597584f8cf4a728e14777dddb8c32"
	fixturePolicy    = "11111111111111111111111111111111111111111111111111111111"
	fixtureAsset     = "54657374546f6b656e"
	fixtureParams    = `{"minFeeCoefficient":45,"minFeeConstant":156253,"maxTransactionSize":16384,"maxValueSize":5000,"stakeCredentialDeposit":"500000000","stakePoolDeposit":"5000000000000","scriptExecutionPrices":{"memory":0.0577,"cpu":0.0000721},"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},"coinsPerUtxoByte":4310,"collateralPercentage":150,"maxCollateralInputs":3,"version":{"major":10,"minor":0},"plutusCostModels":{
"PlutusV2":[205665,812,1,1,1000,571,0,1,1000,24177,4,1,1000,32,117366,10475,4,23000,100,23000,100,23000,100,23000,100,23000,100,23000,100,100,100,23000,100,19537,32,175354,32,46417,4,221973,511,0,1,89141,32,497525,14068,4,2,196500,453240,220,0,1,1,1000,28662,4,2,245000,216773,62,1,1060367,12586,1,208512,421,1,187000,1000,52998,1,80436,32,43249,32,1000,32,80556,1,57667,4,1000,10,197145,156,1,197145,156,1,204924,473,1,208896,511,1,52467,32,64832,32,65493,32,22558,32,16563,32,76511,32,196500,453240,220,0,1,1,69522,11687,0,1,60091,32,196500,453240,220,0,1,1,196500,453240,220,0,1,1,1159724,392670,0,2,806990,30482,4,1927926,82523,4,265318,0,4,0,85931,32,205665,812,1,1,41182,32,212342,32,31220,32,32696,32,43357,32,32247,32,38314,32,35892428,10,9462713,1021,10,38887044,32947,10],
"PlutusV3":[100788,420,1,1,1000,173,0,1,1000,59957,4,1,11183,32,201305,8356,4,16000,100,16000,100,16000,100,16000,100,16000,100,16000,100,100,100,16000,100,94375,32,132994,32,61462,4,72010,178,0,1,22151,32,91189,769,4,2,85848,123203,7305,-900,1716,549,57,85848,0,1,1,1000,42921,4,2,24548,29498,38,1,898148,27279,1,51775,558,1,39184,1000,60594,1,141895,32,83150,32,15299,32,76049,1,13169,4,22100,10,28999,74,1,28999,74,1,43285,552,1,44749,541,1,33852,32,68246,32,72362,32,7243,32,7391,32,11546,32,85848,123203,7305,-900,1716,549,57,85848,0,1,90434,519,0,1,74433,32,85848,123203,7305,-900,1716,549,57,85848,0,1,1,85848,123203,7305,-900,1716,549,57,85848,0,1,955506,213312,0,2,270652,22588,4,1457325,64566,4,20467,1,4,0,141992,32,100788,420,1,1,81663,32,59498,32,20142,32,24588,32,20744,32,25933,32,24623,32,43053543,10,53384111,14333,10,43574283,26308,10,16000,100,16000,100,962335,18,2780678,6,442008,1,52538055,3756,18,267929,18,76433006,8868,18,52948122,18,1995836,36,3227919,12,901022,1,166917843,4307,36,284546,36,158221314,26549,36,74698472,36,333849714,1,254006273,72,2174038,72,2261318,64571,4,207616,8310,4,1293828,28716,63,0,1,1006041,43623,251,0,1,100181,726,719,0,1,100181,726,719,0,1,100181,726,719,0,1,107878,680,0,1,95336,1,281145,18848,0,1,180194,159,1,1,158519,8942,0,1,159378,8813,0,1,107490,3298,1,106057,655,1,1964219,24520,3]}}`
)

type walletFixtureOutput struct {
	address, hash, datum, datumHash string
	index                           uint32
	coin                            uint64
	policy, name, quantity          string
	script                          string
}

func (u walletFixtureOutput) wire() map[string]any {
	value := map[string]any{"ada": map[string]uint64{"lovelace": u.coin}}
	if u.policy != "" {
		value[u.policy] = map[string]string{u.name: u.quantity}
	}
	row := map[string]any{
		"address": u.address, "transaction": map[string]string{"id": u.hash}, "index": u.index,
		"value": value, "datum": u.datum, "datumHash": u.datumHash,
	}
	if u.script != "" {
		row["script"] = map[string]string{"language": "plutus:v3", "cbor": u.script}
	}
	return row
}

func walletFixtureRows() []walletFixtureOutput {
	return []walletFixtureOutput{
		{address: fixtureWallet, hash: fixtureWalletTx, index: 0, coin: 1_000_000_000},
		{address: fixtureWallet, hash: fixtureWalletTx, index: 1, coin: 5_000_000},
		{address: fixtureWallet, hash: fixtureWalletTx, index: 2, coin: 10_000_000, policy: fixturePolicy, name: fixtureAsset, quantity: "500"},
	}
}

type walletFixtureTransport struct {
	t        *testing.T
	outputs  []walletFixtureOutput
	params   string
	evaluate func(*conway.ConwayTransaction) string
	hint     string
	datums   string
}

func (f walletFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.t.Helper()
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	defer r.Body.Close()
	switch r.URL.Path {
	case "/api/v1/asset_utxos":
		if f.hint != "" {
			return reply(f.hint)
		}
		return reply("[]")
	case "/api/v1/datum_info":
		if f.datums == "" {
			f.t.Fatal("unexpected datum lookup")
		}
		return reply(f.datums)
	}
	type outputRef struct {
		Transaction struct {
			ID string `json:"id"`
		} `json:"transaction"`
		Index uint32 `json:"index"`
	}
	var q struct {
		Method string `json:"method"`
		Params struct {
			Addresses        []string    `json:"addresses"`
			OutputReferences []outputRef `json:"outputReferences"`
			Transaction      struct {
				CBOR string `json:"cbor"`
			} `json:"transaction"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		return nil, err
	}
	var result string
	switch q.Method {
	case "queryLedgerState/protocolParameters":
		result = f.params
		if result == "" {
			result = fixtureParams
		}
	case "queryLedgerState/utxo":
		rows := []map[string]any{}
		for _, u := range f.outputs {
			if slices.Contains(q.Params.Addresses, u.address) || slices.ContainsFunc(q.Params.OutputReferences, func(ref outputRef) bool {
				return ref.Transaction.ID == u.hash && ref.Index == u.index
			}) {
				rows = append(rows, u.wire())
			}
		}
		data, err := json.Marshal(rows)
		if err != nil {
			return nil, err
		}
		result = string(data)
	case "evaluateTransaction":
		if f.evaluate == nil {
			f.t.Fatal("local evaluation must not call Ogmios")
		}
		result = f.evaluate(decodeWalletTransaction(f.t, q.Params.Transaction.CBOR))
	default:
		f.t.Fatalf("unexpected provider call: %s", q.Method)
	}
	return reply(`{"jsonrpc":"2.0","id":null,"result":` + result + `}`)
}

func newWalletFixtureClient(t *testing.T, f walletFixtureTransport) *provider.Client {
	t.Helper()
	f.t = t
	return &provider.Client{OgmiosURL: "https://node.test", KoiosURL: "https://indexer.test", HTTP: &http.Client{Transport: f}}
}

func callWalletTool(t *testing.T, f walletFixtureTransport, name, arguments string) string {
	t.Helper()
	c := newWalletFixtureClient(t, f)
	tools := make(map[string]server.Handler)
	RegisterBuilds(tools, c, nil)
	text, err := tools["vector_build_"+name](t.Context(), json.RawMessage(arguments))
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func decodeWalletTransaction(t *testing.T, hexText string) *conway.ConwayTransaction {
	t.Helper()
	raw, err := hex.DecodeString(hexText)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.WitnessSet.VkeyWitnesses.Items()) != 0 || len(tx.WitnessSet.BootstrapWitnesses.Items()) != 0 {
		t.Fatal("transaction contains a signing witness")
	}
	return tx
}

func walletTransactionOf(t *testing.T, text string) (*conway.ConwayTransaction, string) {
	t.Helper()
	_, fenced, found := strings.Cut(text, "\n**Unsigned TX CBOR:**\n```\n")
	hexText, _, closed := strings.Cut(fenced, "\n```")
	if !found || !closed {
		t.Fatalf("no unsigned CBOR: %s", text)
	}
	return decodeWalletTransaction(t, hexText), hexText
}

func walletKeyOfFixture(t *testing.T) common.Blake2b224 {
	t.Helper()
	addr, err := common.NewAddress(fixtureWallet)
	if err != nil {
		t.Fatal(err)
	}
	return addr.PaymentKeyHash()
}

func checkWalletJSON(t *testing.T, tx *conway.ConwayTransaction, text string, roles ...string) walletBuildDetails {
	t.Helper()
	_, fenced, found := strings.Cut(text, "\n```json\n")
	if !found {
		t.Fatalf("missing JSON: %s", text)
	}
	body, _, _ := strings.Cut(fenced, "\n```")
	var got walletBuildDetails
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	key := walletKeyOfFixture(t).String()
	want := ledger.Signer{KeyHash: key, Roles: roles}
	if got.Hash != tx.Hash().String() || got.Fee != tx.Fee().String() || len(got.Signers) != 1 || got.Signers[0].KeyHash != want.KeyHash || !slices.Equal(got.Signers[0].Roles, want.Roles) {
		t.Fatalf("JSON does not describe the built transaction: %s", body)
	}
	line := fmt.Sprintf("**Required signers:** `%s` (%s)\n\n**Unsigned TX CBOR:**", key, strings.Join(roles, "; "))
	if !strings.Contains(text, line) {
		t.Fatalf("missing exact signer line: %s", text)
	}
	return got
}

func txOutputsAt(tx *conway.ConwayTransaction, addr string) []common.TransactionOutput {
	var found []common.TransactionOutput
	for _, out := range tx.Outputs() {
		if out.Address().String() == addr {
			found = append(found, out)
		}
	}
	return found
}

func walletMetadataOf(t *testing.T, tx *conway.ConwayTransaction) common.TransactionMetadatum {
	t.Helper()
	md, ok := tx.Metadata().(common.MetaMap)
	if !ok || len(md.Pairs) != 1 || md.Pairs[0].Key.(common.MetaInt).Value.Uint64() != 674 || tx.AuxDataHash() == nil || *tx.AuxDataHash() != common.Blake2b256Hash(md.Cbor()) {
		t.Fatalf("missing or unbound metadata at label 674: %v", md)
	}
	return md.Pairs[0].Value
}

func TestWalletTransfers(t *testing.T) {
	for _, p := range []struct {
		tool, json, heading string
		amounts             []uint64
	}{
		{"send_apex", fmt.Sprintf(`{"changeAddress":%q,"recipientAddress":%q,"amount":1.005,"metadata":"{\"msg\":\"hi\"}"}`, fixtureWallet, fixtureRecipient),
			"# Unsigned Transaction Built\n\n**Amount:** 1.005 AP3X", []uint64{1_005_000}},
		{"send_apex", fmt.Sprintf(`{"changeAddress":%q,"recipientAddress":%q,"amount":0.85,"metadata":"{\"msg\":\"hi\"}"}`, fixtureWallet, fixtureRecipient),
			"# Unsigned Transaction Built\n\n**Amount:** 0.85 AP3X", []uint64{850_000}},
		{"send_apex", fmt.Sprintf(`{"changeAddress":%q,"recipientAddress":%q,"amount":0.001,"metadata":"{\"msg\":\"hi\"}"}`, fixtureWallet, fixtureRecipient),
			"# Unsigned Transaction Built\n\n**Amount:** 0.84907 AP3X", []uint64{849_070}},
		{"send_tokens", fmt.Sprintf(`{"changeAddress":%q,"recipientAddress":%q,"policyId":%q,"assetName":"TestToken","amount":"9223372036854775809","adaAmount":8.03}`, fixtureWallet, fixtureRecipient, fixturePolicy),
			"# Unsigned Token Transaction Built\n\n**Token:** TestToken\n**Amount:** 9223372036854775809", []uint64{8_030_000}},
		{"transaction", fmt.Sprintf(`{"changeAddress":%q,"outputs":[{"address":%q,"lovelace":2000000},{"address":%q,"lovelace":1000}],"metadata":"{\"msg\":\"hi\"}"}`, fixtureWallet, fixtureRecipient, fixtureRecipient),
			"# Unsigned Transaction Built (Not Submitted)", []uint64{2_000_000, 849_070}},
	} {
		t.Run(p.tool, func(t *testing.T) {
			rows := walletFixtureRows()
			rows[2].quantity = "9223372036854775810"
			text := callWalletTool(t, walletFixtureTransport{outputs: rows}, p.tool, p.json)
			tx, _ := walletTransactionOf(t, text)
			if !strings.HasPrefix(text, p.heading) || len(tx.Collateral()) != 0 || len(tx.Body.RequiredSigners()) != 0 {
				t.Fatalf("wrong payment form: %s", text)
			}
			checkWalletJSON(t, tx, text, "wallet (inputs and fee)")
			found := txOutputsAt(tx, fixtureRecipient)
			var amounts []uint64
			for _, out := range found {
				if raw := out.Cbor(); len(raw) == 0 || raw[0] != 0x82 {
					t.Fatalf("plain payment must use a two-element CBOR array: %x", raw)
				}
				amounts = append(amounts, out.Amount().Uint64())
			}
			if !slices.Equal(amounts, p.amounts) {
				t.Fatalf("recipient amounts: got %v, want %v", amounts, p.amounts)
			}
			if p.tool == "transaction" && !strings.Contains(text, "**Total AP3X:** 2.849070 AP3X") {
				t.Fatalf("batch total must include the lifted payment but not change: %s", text)
			}
			if p.tool == "send_tokens" {
				var policy common.Blake2b224
				if err := policy.UnmarshalText([]byte(fixturePolicy)); err != nil {
					t.Fatal(err)
				}
				if got := found[0].Assets().Asset(policy, []byte("TestToken")); got.String() != "9223372036854775809" {
					t.Fatalf("incorrect token quantity: %v", got)
				}
				if change := txOutputsAt(tx, fixtureWallet); len(change) != 1 || change[0].Assets().Asset(policy, []byte("TestToken")).Uint64() != 1 {
					t.Fatal("wallet did not keep one token")
				}
			} else {
				value := walletMetadataOf(t, tx).(common.MetaMap)
				if len(value.Pairs) != 1 || value.Pairs[0].Key.(common.MetaText).Value != "msg" || value.Pairs[0].Value.(common.MetaText).Value != "hi" {
					t.Fatalf("incorrect metadata value: %v", value)
				}
			}
			left := tx.Fee().Uint64()
			for _, out := range tx.Outputs() {
				left += out.Amount().Uint64()
			}
			var in uint64
			for _, ref := range tx.Inputs() {
				in += rows[ref.Index()].coin
			}
			if in != left {
				t.Fatalf("lovelace not conserved: %d -> %d", in, left)
			}
		})
	}
}

func TestWalletBatchRejectsConflictingLovelace(t *testing.T) {
	args := fmt.Sprintf(`{"changeAddress":%q,"outputs":[{"address":%q,"lovelace":2000000,"assets":{"lovelace":"3000000"}}]}`, fixtureWallet, fixtureRecipient)
	text := callWalletTool(t, walletFixtureTransport{outputs: walletFixtureRows()}, "transaction", args)
	if !strings.Contains(text, "conflicts with assets.lovelace") || strings.Contains(text, "**Unsigned TX CBOR:**") {
		t.Fatalf("conflicting lovelace amounts did not prevent the build: %s", text)
	}
}

func TestWalletTokenTransferFundsChange(t *testing.T) {
	rows := []walletFixtureOutput{
		{address: fixtureWallet, hash: fixtureWalletTx, index: 0, coin: 2_500_000, policy: fixturePolicy, name: fixtureAsset, quantity: "500"},
		{address: fixtureWallet, hash: fixtureWalletTx, index: 1, coin: 10_000_000},
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(fixturePolicy)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name              string
		sent, tokenChange uint64
		coins             uint64
	}{
		{"partial balance", 200, 300, 2_000_000},
		{"entire balance", 500, 0, 2_000_000},
		{"fee for change crosses the minimum", 500, 0, 1_353_000},
	} {
		t.Run(p.name, func(t *testing.T) {
			args := fmt.Sprintf(`{"changeAddress":%q,"recipientAddress":%q,"policyId":%q,"assetName":%q,"amount":"%d","adaAmount":%.6f}`, fixtureWallet, fixtureRecipient, fixturePolicy, fixtureAsset, p.sent, float64(p.coins)/1e6)
			text := callWalletTool(t, walletFixtureTransport{outputs: rows}, "send_tokens", args)
			tx, _ := walletTransactionOf(t, text)
			recipient := txOutputsAt(tx, fixtureRecipient)
			change := txOutputsAt(tx, fixtureWallet)
			if len(tx.Inputs()) != 2 || len(recipient) != 1 || len(change) != 1 {
				t.Fatalf("the payment and its change need both wallet inputs: %s", text)
			}
			name := []byte("TestToken")
			if recipient[0].Amount().Uint64() != p.coins || recipient[0].Assets() == nil || recipient[0].Assets().Asset(policy, name).Uint64() != p.sent {
				t.Fatalf("the recipient did not get the requested amounts: %s", text)
			}
			assets := change[0].Assets()
			if p.tokenChange == 0 && assets != nil || p.tokenChange > 0 && (assets == nil || assets.Asset(policy, name).Uint64() != p.tokenChange) {
				t.Fatalf("incorrect token change: %s", text)
			}
			if tx.Fee().Uint64()+change[0].Amount().Uint64()+p.coins != 12_500_000 {
				t.Fatalf("incorrect AP3X change: %s", text)
			}
			if err := conway.UtxoValidateOutputTooSmallUtxo(tx, 0, nil, &conway.ConwayProtocolParameters{AdaPerUtxoByte: 4310}); err != nil {
				t.Fatalf("the ledger rejected a payment or change output: %v", err)
			}
		})
	}
}

func TestWalletBatchLeavesRoomForWitness(t *testing.T) {
	const maxSize = 16_384
	f := walletFixtureTransport{outputs: []walletFixtureOutput{{address: opsAddress, hash: fixtureWalletTx, coin: 1_000_000_000}}}
	payment := fmt.Sprintf(`{"address":%q,"lovelace":2000000}`, fixtureRecipient)
	args := func(n int) string {
		return fmt.Sprintf(`{"changeAddress":%q,"outputs":[%s%s]}`, opsAddress, strings.Repeat(payment+",", n-1), payment)
	}
	sizes := func(t *testing.T, tx *conway.ConwayTransaction) (unsigned, signed int) {
		t.Helper()
		witness := conway.ConwayTransactionWitnessSet{
			VkeyWitnesses: cbor.NewSetType([]common.VkeyWitness{{Vkey: make([]byte, 32), Signature: make([]byte, 64)}}, true),
		}
		withKey, err := cbor.Encode(&witness)
		if err != nil {
			t.Fatal(err)
		}
		unsigned = len(tx.Cbor())
		return unsigned, unsigned - len(tx.WitnessSet.Cbor()) + len(withKey)
	}

	text := callWalletTool(t, f, "transaction", args(416))
	tx, _ := walletTransactionOf(t, text)
	if _, signed := sizes(t, tx); len(tx.Body.TxOutputs) != 417 || signed > maxSize {
		t.Fatalf("416 payments and change must fit with a witness, got %d bytes", signed)
	}

	// Use a slightly higher limit to distinguish an oversized signed body
	// from a draft that exceeds the limit before the wallet adds its witness.
	loose := f
	loose.params = strings.Replace(fixtureParams, `"maxTransactionSize":16384`, `"maxTransactionSize":16512`, 1)
	boundary := args(438)
	tx, _ = walletTransactionOf(t, callWalletTool(t, loose, "transaction", boundary))
	if unsigned, signed := sizes(t, tx); unsigned > maxSize || signed <= maxSize {
		t.Fatalf("expected a signed-only size violation: unsigned=%d signed=%d", unsigned, signed)
	}
	if text := callWalletTool(t, f, "transaction", boundary); strings.Contains(text, "**Unsigned TX CBOR:**") || !strings.HasPrefix(text, "Failed to build transaction:") {
		t.Fatalf("the tool returned an unsignable draft: %s", text)
	}
}

func TestWalletMetadataCaps(t *testing.T) {
	lists := func(n int) string { return strings.Repeat("[", n) + "1" + strings.Repeat("]", n) }
	for _, p := range []struct{ input, refusal string }{
		{lists(63), ""},
		{lists(64), "The metadata has more than 63 levels of lists and maps."},
		{`{"m":"` + strings.Repeat("😀", 33) + `"}`, "The metadata has a text of 66 characters, and a text of metadata has at most 64."},
		{"[" + strings.Repeat("-24,", 16_383) + "-24]", "The metadata needs more than 16384 bytes, and a transaction has at most 16384."},
		{"[18446744073709551616]", "The metadata has the number 18446744073709552000, and a number of metadata is a whole number between -2^64 and 2^64."},
	} {
		raw, err := json.Marshal(map[string]any{"changeAddress": fixtureWallet, "recipientAddress": fixtureRecipient, "amount": 3, "metadata": p.input})
		if err != nil {
			t.Fatal(err)
		}
		text := callWalletTool(t, walletFixtureTransport{outputs: walletFixtureRows()}, "send_apex", string(raw))
		if p.refusal != "" {
			if !strings.HasPrefix(text, "Failed to build transaction: "+p.refusal+"\n") || strings.Contains(text, "**Unsigned TX CBOR:**") {
				t.Fatalf("unexpected metadata refusal: %s", text)
			}
			continue
		}
		tx, _ := walletTransactionOf(t, text)
		value := walletMetadataOf(t, tx)
		for range 63 {
			value = value.(common.MetaList).Items[0]
		}
		if value.(common.MetaInt).Value.Int64() != 1 {
			t.Fatal("the transaction changed the accepted metadata")
		}
	}
}
