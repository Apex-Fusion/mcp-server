package wallet

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

// The always-succeeds V2 script from build-contracts.test.ts, and the hash
// of the script version byte followed by the single-encoded script.
const (
	fixtureScriptCBOR = "49480100002221200101"
	fixtureScriptHash = "3a888d65f16790950a72daee1f63aa05add6d268434107cfa5b67712"
)

func fixtureScriptAddress(t *testing.T) string {
	t.Helper()
	hash, err := hex.DecodeString(fixtureScriptHash)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, hash, nil)
	if err != nil {
		t.Fatal(err)
	}
	return addr.String()
}

func TestWalletContractLockAndDeploy(t *testing.T) {
	addr := fixtureScriptAddress(t)
	for _, p := range []struct {
		tool, script, datum string
		more                map[string]any
	}{
		{"deploy_contract", fixtureScriptCBOR, "d87980", nil},
		{"interact_contract", fixtureScriptCBOR[2:], "d8799f0102ff", map[string]any{"action": "lock", "datum": "d8799f0102ff", "assets": map[string]string{fixturePolicy + fixtureAsset: "20"}}},
	} {
		t.Run(p.tool, func(t *testing.T) {
			args := map[string]any{"changeAddress": fixtureWallet, "scriptCbor": p.script, "scriptType": "PlutusV2"}
			for key, value := range p.more {
				args[key] = value
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			text := callWalletTool(t, walletFixtureTransport{outputs: walletFixtureRows()}, p.tool, string(raw))
			tx, _ := walletTransactionOf(t, text)
			details := checkWalletJSON(t, tx, text, "wallet (inputs and fee)")
			outs := txOutputsAt(tx, addr)
			if details.ScriptAddress != addr || len(outs) != 1 || outs[0].Amount().Uint64() != 2_000_000 || outs[0].Datum() == nil || hex.EncodeToString(outs[0].Datum().Cbor()) != p.datum {
				t.Fatalf("missing exact script payment with inline datum: %s", text)
			}
			if len(tx.WitnessSet.WsPlutusV2Scripts.Items()) != 0 || len(tx.Collateral()) != 0 {
				t.Fatal("locking an output must not run or attach the script")
			}
			if p.tool == "deploy_contract" {
				if details.ScriptHash != fixtureScriptHash || details.ScriptType != "PlutusV2" || !strings.HasPrefix(text, "# Unsigned Contract Deployment Built\n\n**Script Address:** "+addr) {
					t.Fatalf("incorrect deployment details: %s", text)
				}
			} else {
				var policy common.Blake2b224
				if err := policy.UnmarshalText([]byte(fixturePolicy)); err != nil {
					t.Fatal(err)
				}
				if details.Action != "lock" || outs[0].Assets().Asset(policy, []byte("TestToken")).Uint64() != 20 {
					t.Fatal("lock did not place the requested tokens in the script output")
				}
			}
		})
	}
}

func TestWalletContractSpend(t *testing.T) {
	addr := fixtureScriptAddress(t)
	base := walletFixtureRows()
	rows := append(base, walletFixtureOutput{address: addr, hash: fixtureWalletTx, index: 7, coin: 2_000_000, datum: "d87980"},
		walletFixtureOutput{address: addr, hash: fixtureWalletTx, index: 8, coin: 3_000_000, datum: "d87980"})
	args := fmt.Sprintf(`{"changeAddress":%q,"scriptCbor":%q,"scriptType":"PlutusV2","action":"spend"`, fixtureWallet, fixtureScriptCBOR)
	for _, p := range []struct {
		name, suffix string
		want         []uint32
	}{
		{"sweeps both outputs with local evaluation", "}", []uint32{7, 8}},
		{"spends only the named output", fmt.Sprintf(`,"utxoRef":{"txHash":%q,"outputIndex":7}}`, fixtureWalletTx), []uint32{7}},
	} {
		t.Run(p.name, func(t *testing.T) {
			text := callWalletTool(t, walletFixtureTransport{outputs: rows}, "interact_contract", args+p.suffix)
			tx, _ := walletTransactionOf(t, text)
			checkWalletJSON(t, tx, text, "wallet (inputs, fee and collateral)", "named in the transaction as a required signer")
			var observed []uint32
			for _, in := range tx.Inputs() {
				if in.Index() >= 7 {
					observed = append(observed, in.Index())
				}
			}
			if !slices.Equal(observed, p.want) || len(tx.Collateral()) == 0 || !slices.Equal(tx.RequiredSigners(), []common.Blake2b224{walletKeyOfFixture(t)}) || tx.WitnessSet.WsRedeemers.Len() != len(p.want) {
				t.Fatalf("incorrect spending inputs or signers: %s", text)
			}
			for _, out := range tx.Outputs() {
				if out.Address().String() != fixtureWallet {
					t.Fatal("spend did not return every output to the wallet")
				}
			}
			for _, redeemer := range tx.WitnessSet.WsRedeemers.Iter() {
				if redeemer.ExUnits.Memory == 0 || redeemer.ExUnits.Steps == 0 {
					t.Fatal("spending script was not evaluated")
				}
			}
		})
	}
	t.Run("node fallback uses the hashed datum witness", func(t *testing.T) {
		hash := common.Blake2b256Hash([]byte{0xd8, 0x79, 0x80})
		rows := append(base, walletFixtureOutput{address: addr, hash: fixtureWalletTx, index: 7, coin: 2_000_000, datumHash: hash.String()})
		calls := 0
		f := walletFixtureTransport{
			outputs: rows,
			// Refuse local evaluation of a pre-Conway major version. The
			// fixture node can still give a budget for the same body.
			params: strings.Replace(fixtureParams, `"major":10`, `"major":8`, 1),
			datums: `[{"bytes":"d87980"}]`,
			evaluate: func(tx *conway.ConwayTransaction) string {
				calls++
				var index int
				for i, in := range tx.Inputs() {
					if in.Index() == 7 {
						index = i
					}
				}
				if datums := tx.WitnessSet.WsPlutusData.Items(); len(datums) != 1 || datums[0].Hash() != hash {
					t.Fatal("the node did not receive the datum for the spent hash")
				}
				return fmt.Sprintf(`[{"validator":{"purpose":"spend","index":%d},"budget":{"memory":1000,"cpu":200000}}]`, index)
			},
		}
		text := callWalletTool(t, f, "interact_contract", args+"}")
		tx, _ := walletTransactionOf(t, text)
		if calls == 0 || tx.WitnessSet.WsRedeemers.Len() != 1 {
			t.Fatal("the node evaluation did not produce a spending budget")
		}
	})
}

type walletContractLedger struct {
	common.LedgerState
	utxos []common.Utxo
}

func (l walletContractLedger) UtxoById(id common.TransactionInput) (common.Utxo, error) {
	for _, u := range l.utxos {
		if u.Id.Id() == id.Id() && u.Id.Index() == id.Index() {
			return u, nil
		}
	}
	return common.Utxo{}, fmt.Errorf("no fixture input %s#%d", id.Id(), id.Index())
}

func TestWalletContractSmallSpendPaysWallet(t *testing.T) {
	addr := fixtureScriptAddress(t)
	f := walletFixtureTransport{outputs: []walletFixtureOutput{
		{address: fixtureWallet, hash: fixtureWalletTx, coin: 5_000_000},
		{address: addr, hash: fixtureWalletTx, index: 7, coin: 1_000_000, datum: "d87980", script: "450101002499"},
	}}
	args := fmt.Sprintf(`{"changeAddress":%q,"scriptCbor":%q,"scriptType":"PlutusV2","action":"spend"}`, fixtureWallet, fixtureScriptCBOR)
	text := callWalletTool(t, f, "interact_contract", args)
	tx, _ := walletTransactionOf(t, text)
	outs, collateral := txOutputsAt(tx, fixtureWallet), tx.Collateral()
	if len(tx.Inputs()) != 2 || len(collateral) != 1 || collateral[0].Index() != 0 || tx.WitnessSet.WsRedeemers.Len() != 1 ||
		len(outs) != 1 || outs[0].Amount().Uint64() <= 5_000_000 || outs[0].Amount().Uint64()+tx.Fee().Uint64() != 6_000_000 {
		t.Fatalf("a 1 AP3X collection must pay the wallet, not become a fee: %s", text)
	}

	c := newWalletFixtureClient(t, f)
	inputs, err := c.ByRef(t.Context(), []string{fixtureWalletTx + "#0", fixtureWalletTx + "#7"})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 2 || inputs[1].Id.Index() != 7 {
		t.Fatal("the ledger view did not resolve both transaction inputs")
	}
	if _, ok := inputs[1].Output.ScriptRef().(common.PlutusV3Script); !ok {
		t.Fatal("the resolved V2 input must carry the unrelated V3 reference script")
	}
	params, err := c.Parameters(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pp := &conway.ConwayProtocolParameters{CostModels: map[uint][]int64{1: params.CostModels["PlutusV2"], 2: params.CostModels["PlutusV3"]}}
	if err := conway.UtxoValidateScriptDataHash(tx, 0, walletContractLedger{utxos: inputs}, pp); err != nil {
		t.Fatalf("the ledger rejected the V2 spend's integrity hash: %v", err)
	}
}

func TestWalletContractRefusals(t *testing.T) {
	addr := fixtureScriptAddress(t)
	rows := append(walletFixtureRows(), walletFixtureOutput{address: addr, hash: fixtureWalletTx, index: 7, coin: 2_000_000, datum: "d87980"})
	for _, p := range []struct{ tool, script, args, want string }{
		{"deploy_contract", "a0", "", "scriptCbor is not one CBOR byte string:"},
		{"deploy_contract", fixtureScriptCBOR, `,"initialDatum":""`, "initialDatum is not well-formed CBOR:"},
		{"interact_contract", fixtureScriptCBOR, `,"action":"lock","datum":"` + strings.Repeat("81", 65) + `00"`, "datum is nested deeper than 64 levels."},
		{"interact_contract", fixtureScriptCBOR, `,"action":"spend","redeemer":"` + strings.Repeat("00", 16_385) + `"`, "redeemer has 32770 hex characters, and the most is 32768"},
		{"interact_contract", fixtureScriptCBOR, fmt.Sprintf(`,"action":"spend","utxoRef":{"txHash":%q,"outputIndex":0}`, fixtureWalletTx), "is not at script address " + addr},
	} {
		args := fmt.Sprintf(`{"changeAddress":%q,"scriptCbor":%q,"scriptType":"PlutusV2"%s}`, fixtureWallet, p.script, p.args)
		text := callWalletTool(t, walletFixtureTransport{outputs: rows}, p.tool, args)
		if !strings.Contains(text, p.want) || strings.Contains(text, "**Unsigned TX CBOR:**") {
			t.Fatalf("expected refusal %q: %s", p.want, text)
		}
	}
}
