package ledger

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
)

func TestSignedBudgetCountsEveryKeyOnce(t *testing.T) {
	wallet, err := common.NewAddress("addr1vycjlux4jerlds2xa58qd9zy78jy96keugjr5tr9w0cd5us3dr78y")
	if err != nil {
		t.Fatal(err)
	}
	out := apollo.NewBabbageOutput(wallet, apollo.NewSimpleValue(10_000_000), nil, nil)
	chain := &Chain{ctx: t.Context(), Address: wallet, StartMS: 1756485600000,
		Params: backend.ProtocolParameters{MinFeeConstant: 156253, MinFeeCoefficient: 45, MaxTxSize: 16384, CoinsPerUtxoByte: "4310"},
		Wallet: []common.Utxo{{Id: shelley.ShelleyTransactionInput{TxId: common.Blake2b256{1}}, Output: &out}},
	}
	build := func(until int64) (Build, error) {
		tx, err := chain.NewTx()
		if err != nil {
			return Build{}, err
		}
		tx.AddRequiredSigner(wallet.PaymentKeyHash())
		tx.AddRequiredSigner(common.Blake2b224{2})
		tx.PayToAddress(wallet, 2_000_000)
		if err := chain.Window(tx, chain.StartMS+1000, until); err != nil {
			return Build{}, err
		}
		return Finish(tx, 0)
	}
	now, err := chain.ReadyTime(0)
	if err != nil {
		t.Fatal(err)
	}
	until := now + time.Hour.Milliseconds()
	b, err := build(until)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(b.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Size an independent encoding with two real-width signatures. Both keys
	// are named and one of them also funds the transfer.
	ws := tx.WitnessSet
	ws.SetCbor(nil)
	keys := make([]common.VkeyWitness, 2)
	for i := range keys {
		keys[i].Vkey, keys[i].Signature = make([]byte, 32), make([]byte, 64)
		keys[i].Vkey[0] = byte(i + 1)
	}
	ws.VkeyWitnesses = cbor.NewSetType(keys, true)
	signed, err := cbor.Encode([]any{tx.Body, ws, true, nil})
	if err != nil {
		t.Fatal(err)
	}
	if b.Fee != int64(156253+45*len(signed)) || len(b.Outputs) != 2 || b.Outputs[0].OutputAmount.Amount != 2_000_000 || b.Outputs[1].OutputAmount.Amount+uint64(b.Fee) != 8_000_000 {
		t.Fatalf("incorrect fee or change: fee %d for %d signed bytes, outputs %v", b.Fee, len(signed), b.Outputs)
	}
	chain.Params.MaxTxSize = len(signed)
	if _, err := build(until); err != nil {
		t.Fatalf("signed size at maximum: %v", err)
	}
	chain.Params.MaxTxSize--
	if _, err := build(until); err == nil || !strings.Contains(err.Error(), "signed transaction size") {
		t.Fatalf("one byte above the signed maximum: %v", err)
	}
	chain.Params.MaxTxSize = 16384
	if _, err := build(now - 1000); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired draft: %v", err)
	}
}
