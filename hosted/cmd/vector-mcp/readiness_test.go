package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

func TestReadinessRequiresMatchingNetworksAndLiveConfiguration(t *testing.T) {
	const params = `{"minFeeCoefficient":45,"minFeeConstant":156253,"maxTransactionSize":16384,"maxValueSize":5000,
		"stakeCredentialDeposit":5000000,"stakePoolDeposit":200000000,"minUtxoDepositCoefficient":4310,
		"scriptExecutionPrices":{"memory":"577/10000","cpu":"721/10000000"},
		"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},"maxCollateralInputs":3,
		"collateralPercentage":150,"plutusCostModels":{"plutus:v3":[1]},"version":{"major":10,"minor":0}}`
	for _, tc := range []struct {
		name   string
		koios  string
		prices string
		deploy *deployment.Deployment
		want   int
	}{
		{"same network", `"103"`, params, nil, 200},
		{"different networks", `101`, params, nil, 503},
		{"no network magic", `null`, params, nil, 503},
		{"missing prices", `103`, `{}`, nil, 503},
		{"missing identity config", `103`, params, &deployment.Deployment{ConfigSealHash: strings.Repeat("ab", 28)}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/genesis" {
					fmt.Fprintf(w, `[{"networkmagic":%s}]`, tc.koios)
					return
				}
				var req struct {
					Method string
					Params struct{ Era string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				switch req.Method {
				case "queryNetwork/genesisConfiguration":
					if req.Params.Era != "shelley" {
						t.Error("expected Shelley genesis")
					}
					fmt.Fprint(w, `{"result":{"networkMagic":103}}`)
				case "queryNetwork/tip":
					fmt.Fprint(w, `{"result":{"slot":12}}`)
				case "queryLedgerState/protocolParameters":
					fmt.Fprintf(w, `{"result":%s}`, tc.prices)
				case "queryLedgerState/utxo":
					fmt.Fprint(w, `{"result":[]}`)
				default:
					t.Errorf("unexpected operation %q", req.Method)
				}
			}))
			defer upstream.Close()
			c := &provider.Client{HTTP: upstream.Client(), OgmiosURL: upstream.URL, KoiosURL: upstream.URL}
			w := httptest.NewRecorder()
			readiness(c, tc.deploy).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if w.Code != tc.want {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
			if tc.want == 200 {
				var proof networkProof
				if json.Unmarshal(w.Body.Bytes(), &proof) != nil || proof.Status != "ok" || proof.OgmiosMagic != 103 || proof.KoiosMagic != 103 || proof.Families == nil || len(proof.Families) != 0 {
					t.Fatalf("unexpected proof: %s", w.Body)
				}
			}
		})
	}
}
