package ledger

import (
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
)

func TestFundingSelectsLegalCollateral(t *testing.T) {
	address, err := common.NewAddress("addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		amounts    []uint64
		seed       int
		input      int
		pin        bool
		collateral int
	}{
		{name: "dust return first", amounts: []uint64{5_500_000, 10_000_000}, seed: -1, input: 0, collateral: 1},
		{name: "dust return last", amounts: []uint64{10_000_000, 5_500_000}, seed: -1, input: 1, collateral: 0},
		{name: "no unnecessary collateral return", amounts: []uint64{10_000_000, 5_000_000}, seed: -1, input: 0, collateral: 1},
		{name: "dust return only", amounts: []uint64{5_500_000}, seed: -1, input: -1, collateral: -1},
		{name: "seed is sole usable collateral", amounts: []uint64{5_500_000, 5_000_000}, seed: 1, input: 1, collateral: 1},
		{name: "separate from explicit input", amounts: []uint64{5_000_000, 10_000_000}, seed: -1, input: 0, pin: true, collateral: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &Chain{ctx: t.Context(), Address: address, Params: backend.ProtocolParameters{
				MinFeeConstant: 156253, MinFeeCoefficient: 45, MaxTxSize: 16384,
				CollateralPercent: 150, MaxCollateralInputs: 3, CoinsPerUtxoByte: "4310",
			}}
			for i, amount := range tc.amounts {
				out := apollo.NewBabbageOutput(address, apollo.NewSimpleValue(amount), nil, nil)
				chain.Wallet = append(chain.Wallet, common.Utxo{
					Id: shelley.ShelleyTransactionInput{TxId: common.Blake2b256{byte(i + 1)}}, Output: &out,
				})
			}
			plan, err := chain.NewTx()
			if err != nil {
				t.Fatal(err)
			}
			if tc.seed >= 0 {
				plan.AddSeed(chain.Wallet[tc.seed])
			} else if tc.pin {
				plan.AddInput(chain.Wallet[tc.input])
			}
			// Only assemble the draft. Do not evaluate this fixture script.
			script := common.PlutusV3Script{1, 2}
			unit := apollo.NewUnit(script.Hash().String(), "01", 1)
			plan.AttachScript(script)
			plan.Issue(unit, common.Datum{Data: plutus.Constr(0)})
			plan.PayToAddress(address, 2_000_000, unit)
			built, err := plan.complete(500_000)
			if tc.collateral < 0 {
				if err == nil {
					t.Fatal("built a transaction with a collateral return below the minimum")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tx := built.GetTx()
			if keys := tx.Collateral(); len(keys) != 1 || evaluationKey(keys[0]) != evaluationKey(chain.Wallet[tc.collateral].Id) {
				t.Fatalf("wrong collateral: %v", keys)
			}
			if keys := tx.Inputs(); len(keys) != 1 || evaluationKey(keys[0]) != evaluationKey(chain.Wallet[tc.input].Id) {
				t.Fatalf("wrong regular inputs: %v", keys)
			}
			if tx.Body.TxFee != 500_000 || plan.changeIndex(built) != 1 {
				t.Fatalf("wrong fee or change: %d, %v", tx.Body.TxFee, tx.Body.TxOutputs)
			}
			if tx.Body.TxTotalCollateral != 5_000_000 {
				t.Fatalf("wrong total collateral: %d", tx.Body.TxTotalCollateral)
			}
			returnCoin := tc.amounts[tc.collateral] - 5_000_000
			if ret := tx.Body.TxCollateralReturn; (ret != nil) != (returnCoin != 0) || ret != nil && ret.Amount().Uint64() != returnCoin {
				t.Fatalf("wrong collateral return: %v", ret)
			}
		})
	}
}
