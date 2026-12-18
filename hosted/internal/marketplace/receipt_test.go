package marketplace

import (
	"strings"
	"testing"
)

// The template's independently produced vector from
// packages/builder/test/fixtures/template-receipt.fixture.ts.
func TestHostedTemplateReceipt(t *testing.T) {
	const receipt = `{"prompt_hash":"ced2ea09c099fa419ee67ddf75b8626cb345d0d556509b0c9cc09e4f4cb43b01","response_hash":"f7a29c91f05d85bf4b5e23ff04aa6c635d5260eee32d3a78094985dbd532d4d0","model":"cafe\u0301-8b","prompt_tokens":17,"completion_tokens":42,"wallclock_ms":1234,"supplier_pkh":"5742c1af8a144db8b8102085de379cf9c88927bdb39efe80e518519e","escrow_ref":"9ce83e6d4f8cbcb02e7cf88d16a178d356eee1afe77d7a2c4cb2bf9793c3e179#0"}`
	const key = "c07e6a3c48104c8b95cb9309e6d5f437e13cdf6158e8fcb94a7ac4a53a8ad3be"
	const sig = "a851482d19d4cfd0ba9555aa1ac9379c71ab541780997a2e5db6434017dd999aa1a28dcd9b651b02f4ded619c87aa2e9b0c94238bb3d6360dda5ea6f21ee790a"
	const hash = "16602cfaf8c084775ca2d37aae36a0a4f27e37cc66e57736d710302732117f77"
	const ref = "9ce83e6d4f8cbcb02e7cf88d16a178d356eee1afe77d7a2c4cb2bf9793c3e179#0"
	const supplier = "5742c1af8a144db8b8102085de379cf9c88927bdb39efe80e518519e"
	const prompt = "ced2ea09c099fa419ee67ddf75b8626cb345d0d556509b0c9cc09e4f4cb43b01"
	const result = Payload("Weather report for Zagreb\ntemperature: 14 C\nwind from the e\u0301ast, gusting\n")
	obj, err := decodeJobReceipt([]byte(receipt))
	if err != nil {
		t.Fatal(err)
	}
	base := jobReceiptInput{receipt: obj, result: new(result), signature: sig, ref: ref, key: key, supplier: supplier, prompt: prompt, submitted: &jobSubmittedReceipt{hash: hash}}
	for _, tc := range []struct {
		name, verdict string
		change        func(*jobReceiptInput)
		states        map[int]string
	}{
		{name: "original", verdict: "verified"},
		{name: "case of signature is committed", verdict: "failed", change: func(i *jobReceiptInput) { i.signature = strings.ToUpper(i.signature) }, states: map[int]string{jobReceiptChain: "fail"}},
		{name: "changed signature", verdict: "failed", change: func(i *jobReceiptInput) { i.signature = "b" + i.signature[1:] }, states: map[int]string{jobReceiptSignature: "fail", jobReceiptChain: "fail"}},
		{name: "result normalization changes its hash", verdict: "failed", change: func(i *jobReceiptInput) { i.result = new(Payload(strings.ReplaceAll(string(result), "e\u0301", "é"))) }, states: map[int]string{jobReceiptResponse: "fail"}},
		{name: "untrusted supplier key", verdict: "failed", change: func(i *jobReceiptInput) { i.supplier = strings.Repeat("75", 28) }, states: map[int]string{jobReceiptSupplier: "fail"}},
		{name: "different prompt", verdict: "failed", change: func(i *jobReceiptInput) { i.prompt = strings.Repeat("ce", 32) }, states: map[int]string{jobReceiptPrompt: "fail"}},
		{name: "different layout", verdict: "failed", change: func(i *jobReceiptInput) { i.agent = new("did:vector:" + strings.Repeat("ae", 32)) }, states: map[int]string{jobReceiptFields: "fail"}},
		{name: "no result and no Submitted output", verdict: "incomplete", change: func(i *jobReceiptInput) { i.result, i.submitted = nil, nil }, states: map[int]string{jobReceiptResponse: "skipped", jobReceiptChain: "skipped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			if tc.change != nil {
				tc.change(&in)
			}
			checks, verdict := checkJobReceipt(in)
			if verdict != tc.verdict {
				t.Fatalf("verdict = %q; want %q (%+v)", verdict, tc.verdict, checks)
			}
			for i, check := range checks {
				want := tc.states[i]
				if want == "" {
					want = "pass"
				}
				if check.state != want {
					t.Errorf("%s = %+v; want %s", jobCheckLabels[i].name, check, want)
				}
			}
		})
	}
}

func TestHostedReceiptCanonicalJSON(t *testing.T) {
	const raw = `{"arr":[-0,1e-7,1e20,1E21,1e400,9007199254740993,"\udfff"],"10":10,"2":2,"é":"cafe\u0301","e\u0301":"earlier in UTF-16 order","\ue000":1,"\ud800":2,"🐱":3}`
	const want = `{"2":2,"10":10,"arr":[0,1e-7,100000000000000000000,1e+21,null,9007199254740992,"\udfff"],"é":"café","\ud800":2,"🐱":3,"":1}`
	v, ok := parseJobJSON(raw)
	if !ok {
		t.Fatal("JSON vector did not parse")
	}
	if got := string(appendJobJSON(nil, v, true)); got != want {
		t.Fatalf("canonical JSON = %s; want %s", got, want)
	}
	// A receipt can arrive as JSON text. The outer parse already decodes
	// the surrogate while the inner parse still has to decode the newline.
	obj, err := decodeJobReceipt([]byte(`"{\"model\":\"\ud800\\n\"}"`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(appendJobJSON(nil, obj, true)), `{"model":"\ud800\n"}`; got != want {
		t.Fatalf("canonical receipt text = %s; want %s", got, want)
	}
}
