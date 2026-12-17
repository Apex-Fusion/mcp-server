package marketplace

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
)

func TestAdvertModelAfterValidation(t *testing.T) {
	const name = "vector_build_marketplace_post_advert"
	var tools map[string]struct {
		Input json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(contract.ToolSchemas, &tools); err != nil {
		t.Fatal(err)
	}
	rules, err := contract.Compile(tools[name].Input)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, model string
		valid       bool
	}{
		{"unpaired surrogate", `"v1-\uD800"`, false},
		{"replacement character", `"v1-\uFFFD"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"changeAddress":"addr1vyqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqkdl5mw",` +
				`"capability_id":"research.summary.v1","model":` + tc.model + `,"max_output_tokens":0,` +
				`"max_processing_ms":1.8e5,"price_lovelace":1000000,"endpoint_url":"https://agent.example/v1"}`
			raw, err := rules.Parse(name, json.RawMessage(input))
			if err != nil {
				t.Fatal(err)
			}
			var in advertLegacyPostInput
			if err := json.Unmarshal(raw, &in); err != nil {
				t.Fatal(err)
			}
			var advert Advert
			err = in.apply(&advert, "")
			if !tc.valid {
				if err == nil || !strings.Contains(err.Error(), "model is not text that UTF-8 carries unchanged") {
					t.Fatalf("wrong model refusal: %v", err)
				}
				return
			}
			if err != nil || advert.Model != "v1-\ufffd" || advert.MaxProcessingMS != 180_000 || advert.BuyerBond != 1_000_000 || advert.SupplierBond != 1_000_000 {
				t.Fatalf("wrong model or advert terms: %+v, %v", advert, err)
			}
		})
	}
}
