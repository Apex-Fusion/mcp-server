package marketplace

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const postTestNow int64 = 1_786_529_974_711

func postTestAdvert() Advert {
	return Advert{
		Supplier: strings.Repeat("22", 28), Capability: "demo.text.stats.v1", Model: "echo-v1", Endpoint: "https://ignored@BÜCHER.example:443/jobs",
		Status: "Active", AgentID: strings.Repeat("ae", 32), MaxOutputTokens: 256, MaxProcessingMS: 60_000,
		Price: 100_000, SupplierBond: 100_000, BuyerBond: 100_000,
	}
}

func postTestAddress(t *testing.T, typ uint8, fill byte) common.Address {
	t.Helper()
	a, err := common.NewAddressFromParts(typ, common.AddressNetworkMainnet, bytes.Repeat([]byte{fill}, 28), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestPostEscrowGoldens(t *testing.T) {
	const prompt = "7640bd471ad928e494f051cb5eed2f29dce05e39cc35c703d696cc63d4bc5783"
	const spec = "2d0f6da481c49f79b1297fea6958cbeb404e102df8aa30acdf34c1a54129c6ef"
	wallet := postTestAddress(t, common.AddressTypeKeyNone, 0x11)
	buyer := wallet.PaymentKeyHash()
	ref := "\ufeff" + strings.Repeat("ad", 32) + "#9\u00a0\ufeff"
	deadline := postTestNow + 61_000
	for _, tc := range []struct {
		layout, golden string
		lock           int64
	}{
		{"legacy", "d8798e581c11111111111111111111111111111111111111111111111111111111581c22222222222222222222222222222222222222222222222222222222d879825820adadadadadadadadadadadadadadadadadadadadadadadadadadadadadadadad1b00000000000000095264656d6f2e746578742e73746174732e76315820" + spec + "5820" + prompt + "1b00000000000186a01b00000000000186a01b00000000000186a01b0000019ff57cf7ff1b0000019ff57c09b7d87a80d87a80d87980", 2_192_070},
		{"identity", "d8799f581c11111111111111111111111111111111111111111111111111111111581c22222222222222222222222222222222222222222222222222222222d8799f5820adadadadadadadadadadadadadadadadadadadadadadadadadadadadadadadad09ff5264656d6f2e746578742e73746174732e76315820" + spec + "5820" + prompt + "1a000186a01a000186a01a000186a01b0000019ff57cf7ff1b0000019ff57c09b7d87a80d87a80d879805820aeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaeaed8799fd8799fd8799fd8799f581c11111111111111111111111111111111111111111111111111111111ffd87a80ffd87a80ffffff", 2_579_970},
	} {
		t.Run(tc.layout, func(t *testing.T) {
			a := postTestAdvert()
			refund := wallet.String()
			address := postTestAddress(t, common.AddressTypeScriptNone, 0xaa)
			if tc.layout == "legacy" {
				a.AgentID, refund = "", ""
				var err error
				address, err = common.NewAddress(postLegacyEscrowAddress)
				if err != nil {
					t.Fatal(err)
				}
			}
			plan, err := planPostEscrow(a, ref, buyer.String(), "count the words", postTestNow, &deadline, refund)
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.golden; hex.EncodeToString(plan.Datum) != want {
				t.Fatalf("escrow datum = %x\nwant           %s", plan.Datum, want)
			}
			if plan.PromptHash != prompt || plan.EndpointHost != "xn--bcher-kva.example" || plan.Lock != tc.lock || plan.DeliverBy != deadline || plan.ValidTo != postTestNow+1_000 {
				t.Fatalf("wrong escrow terms: %+v", plan)
			}
			chain, reserved := postTestWallet(t, wallet.String())
			datum, err := ledger.Datum(plan.Datum)
			if err != nil {
				t.Fatal(err)
			}
			b, kept, err := finishEscrowPost(chain, &apollo.Payment{Lovelace: plan.Lock, Receiver: address, IsInline: true, Datum: &datum}, buyer, postTestNow-60_000, plan.ValidTo)
			if err != nil {
				t.Fatal(err)
			}
			if err := AssertEscrowOutputZero(b, address.String(), plan); err != nil {
				t.Fatal(err)
			}
			wire, err := hex.DecodeString(b.CBOR)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := conway.NewConwayTransactionFromCbor(wire)
			if err != nil {
				t.Fatal(err)
			}
			if signers := tx.RequiredSigners(); len(signers) != 1 || signers[0] != buyer {
				t.Fatalf("wrong signer set: %v", signers)
			}
			if !kept || b.Fee < 500_000 {
				t.Fatalf("reserved collateral = %v, fee = %d", kept, b.Fee)
			}
			for _, input := range tx.Inputs() {
				if input.Id().String() == reserved {
					t.Fatal("Post spent the output reserved for Accept or Reclaim")
				}
			}
		})
	}
}

type postTestTransport func(*http.Request) (*http.Response, error)

func (f postTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func postTestWallet(t *testing.T, wallet string) (*ledger.Chain, string) {
	t.Helper()
	reserve := strings.Repeat("c1", 32)
	c := &provider.Client{OgmiosURL: "https://node.invalid", HTTP: &http.Client{Transport: postTestTransport(func(r *http.Request) (*http.Response, error) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			return nil, err
		}
		var body string
		switch call.Method {
		case "queryLedgerState/protocolParameters":
			body = `{"result":{"version":{"major":10},"minFeeCoefficient":44,"minFeeConstant":155381,"maxTransactionSize":{"bytes":16384},"maxValueSize":{"bytes":5000},"stakeCredentialDeposit":2000000,"stakePoolDeposit":500000000,"minUtxoDepositCoefficient":4310,"scriptExecutionPrices":{"memory":"577/10000","cpu":"721/10000000"},"maxExecutionUnitsPerTransaction":{"memory":14000000,"cpu":10000000000},"maxCollateralInputs":3,"collateralPercentage":150,"plutusCostModels":{"plutus:v1":[1]}}}`
		case "queryLedgerState/utxo":
			const output = `{"transaction":{"id":%q},"index":0,"address":%q,"value":{"ada":{"lovelace":%d}}}`
			body = `{"result":[` + fmt.Sprintf(output, reserve, wallet, 5_000_000) + `,` + fmt.Sprintf(output, strings.Repeat("c2", 32), wallet, 12_000_000) + `]}`
		case "queryNetwork/startTime":
			body = `{"result":"2025-08-29T14:00:00Z"}`
		default:
			return nil, fmt.Errorf("unexpected node request %s", call.Method)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	chain, err := ledger.Open(t.Context(), c, wallet)
	if err != nil {
		t.Fatal(err)
	}
	return chain, reserve
}

func TestVaultEscrowAmounts(t *testing.T) {
	a := postTestAdvert()
	buyer := strings.Repeat("11", 28)
	ref := strings.Repeat("ad", 32) + "#9"
	vault := postTestAddress(t, common.AddressTypeScriptNone, 0xb0).String()
	// Returned { owner: PrincipalKey { hash: buyer, organisation: None } }
	refundDatum, err := hex.DecodeString("d87a9fd8799f581c" + buyer + "d87a80ffff")
	if err != nil {
		t.Fatal(err)
	}
	lo, hi := postTestNow-60_000, postTestNow+1_800_000
	plan := func(a Advert, capped bool) (EscrowPlan, error) {
		return PlanVaultEscrow(a, ref, buyer, "count the words", lo, hi, vault, refundDatum, capped)
	}
	p, err := plan(a, true)
	if err != nil {
		t.Fatal(err)
	}
	d, err := decodeEscrowDatum(p.Datum, true)
	if err != nil {
		t.Fatal(err)
	}
	const wantLock = 2_760_990
	if p.Lock != wantLock || p.Price != a.Price || p.SupplierBond != a.SupplierBond || p.BuyerBond != wantLock-a.Price-a.SupplierBond ||
		d.price+d.buyerBond+d.supplierBond != p.Lock || d.buyerBond != p.BuyerBond {
		t.Fatalf("Pay must put the full minimum lock into the datum amounts: %+v; datum price, buyer bond and supplier bond %d, %d, %d", p, d.price, d.buyerBond, d.supplierBond)
	}
	posted, err := plutus.Number(d.constr.Fields[escrowPostedAt])
	if err != nil || posted != lo+60_000 || p.ValidTo != hi || p.DeliverBy != hi+60_000+180_000 {
		t.Fatalf("Pay does not keep the supplier's full processing window: posted_at=%d, deliver_by=%d, valid_to=%d", posted, p.DeliverBy, p.ValidTo)
	}
	if d.refund == nil || d.refund.address.String() != vault || !d.refund.inline {
		t.Fatal("Pay must refund to the vault address with an inline datum")
	}
	inline, err := escrowInlineRefund(p.Datum)
	if err != nil || !bytes.Equal(inline, refundDatum) {
		t.Fatalf("Pay lost the Returned refund datum: %x (%v)", inline, err)
	}
	a.Price = 10_000_000_000 - a.BuyerBond - a.SupplierBond
	if p, err := plan(a, true); err != nil || p.Lock != 10_000_000_000 || p.BuyerBond != a.BuyerBond {
		t.Fatalf("Pay must allow the cap exactly: lock=%d, buyer bond=%d (%v)", p.Lock, p.BuyerBond, err)
	}
	a.Price++
	_, err = plan(a, true)
	var refusal *PlanRefusal
	if !errors.As(err, &refusal) || refusal.Fault != "value_cap" {
		t.Fatalf("Pay one lovelace over the cap: got %v", err)
	}
	if p, err := plan(a, false); err != nil || p.Lock != 10_000_000_001 || p.Lock != p.Price+p.BuyerBond+p.SupplierBond {
		t.Fatalf("ledger_decides must pass the amount unchanged to the node: lock=%d (%v)", p.Lock, err)
	}
}

func TestPostCommitmentJavaScriptStrings(t *testing.T) {
	var p Payload
	if err := json.Unmarshal([]byte(`"e\u0301\ud800\u2028 <&\"\\\n"`), &p); err != nil {
		t.Fatal(err)
	}
	const want = "b0e71285d6bde9e7a41fe86d10cf688e4c35e81781390ed7e209cedbd37e4f57"
	if h := PromptHash(string(p)); h != want {
		t.Fatalf("prompt hash = %s; want %s", h, want)
	}
	if err := json.Unmarshal([]byte("\"\xed\xa0\x80\\n\""), &p); err != nil {
		t.Fatal(err)
	}
	if wire := WirePayload(string(p)); wire != `[{"content":"\ud800\n","role":"user"}]` {
		t.Fatalf("wire payload replaced the lone surrogate from the inner string: %q", wire)
	}
	// NFC may reorder marks across the 30-nonstarter stream-safe boundary.
	marks := strings.Repeat("\u0315", 31)
	if wire := WirePayload("e" + marks + "\u0301"); wire != `[{"content":"é`+marks+`","role":"user"}]` {
		t.Fatalf("wire payload changed the combining run: %q", wire)
	}
}

func TestPostLegacySwitch(t *testing.T) {
	const refusal = "the advert uses the legacy layout"
	for _, tc := range []struct {
		result, want string
	}{
		{`{"slot":37226740}`, ""},
		{`{"slot":37226741}`, refusal},
		{`{}`, "The node did not report a usable chain tip"},
	} {
		c := &provider.Client{OgmiosURL: "https://node.invalid", HTTP: &http.Client{Transport: postTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":` + tc.result + `}`))}, nil
		})}}
		err := AssertBeforeSwitch(t.Context(), c, refusal)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("legacy layout at tip %s: got %v; want %q", tc.result, err, tc.want)
		}
	}
}
