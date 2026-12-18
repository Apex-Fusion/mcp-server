package wallet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
)

type walletAssets map[common.Blake2b224]map[cbor.ByteString]*big.Int

func (a *walletAssets) add(unit string, qty uint64) error {
	var policy common.Blake2b224
	if len(unit) < 56 || len(unit) > 120 || policy.UnmarshalText([]byte(unit[:56])) != nil {
		return errors.New("Invalid asset unit: expected a 56-character policy id followed by up to 32 bytes of hex")
	}
	name, err := hex.DecodeString(unit[56:])
	if err != nil {
		return errors.New("Invalid asset name: expected up to 32 bytes of hex")
	}
	if qty == 0 {
		return nil
	}
	if *a == nil {
		*a = make(walletAssets)
	}
	assets := (*a)[policy]
	if assets == nil {
		assets = make(map[cbor.ByteString]*big.Int)
		(*a)[policy] = assets
	}
	key := cbor.NewByteString(name)
	if _, present := assets[key]; present {
		return errors.New("Duplicate asset unit in transaction output")
	}
	assets[key] = new(big.Int).SetUint64(qty)
	return nil
}

func walletOutputAmount(lovelace float64, entries map[string]string) (uint64, walletAssets, error) {
	if math.IsInf(lovelace, 0) || math.Trunc(lovelace) != lovelace {
		return 0, nil, fmt.Errorf("The number %s cannot be converted to a BigInt because it is not an integer", walletNumber(lovelace))
	}
	if lovelace < 0 || lovelace >= 0x1p64 {
		return 0, nil, errors.New("Lovelace amount is outside the unsigned 64-bit range")
	}
	coins := uint64(lovelace)
	if text, ok := entries["lovelace"]; ok {
		n, err := walletQuantity(text)
		if err != nil {
			return 0, nil, err
		}
		if n != coins {
			return 0, nil, errors.New("The output lovelace amount conflicts with assets.lovelace")
		}
	}
	var assets walletAssets
	for unit, text := range entries {
		if unit == "lovelace" {
			continue
		}
		qty, err := walletQuantity(text)
		if err != nil {
			return 0, nil, err
		}
		if err := assets.add(unit, qty); err != nil {
			return 0, nil, err
		}
	}
	return coins, assets, nil
}

// BigInt accepts decimal strings and unsigned 0x, 0o and 0b forms. Read
// quantities from the string, not through a floating-point number.
func walletQuantity(text string) (uint64, error) {
	s := ledger.Trim(text)
	if s == "" {
		return 0, nil
	}
	digits, base := strings.TrimPrefix(s, "+"), 10
	if len(s) > 2 && s[0] == '0' {
		switch s[1] | 32 {
		case 'x':
			digits, base = s[2:], 16
		case 'o':
			digits, base = s[2:], 8
		case 'b':
			digits, base = s[2:], 2
		}
	}
	if strings.HasPrefix(s, "-") {
		if n, err := strconv.ParseUint(s[1:], 10, 64); err == nil && n == 0 {
			return 0, nil
		}
		return 0, errors.New("Asset quantities must not be negative")
	}
	n, err := strconv.ParseUint(digits, base, 64)
	if errors.Is(err, strconv.ErrRange) {
		return 0, errors.New("Asset quantity is outside the unsigned 64-bit range")
	}
	if err != nil {
		return 0, fmt.Errorf("Cannot convert %.80s to a BigInt", text)
	}
	return n, nil
}

// Apollo's Unit is signed for minting. A payment, unlike a mint, can carry
// the full unsigned 64-bit asset quantity. Keep that value in the output.
type walletPayment struct {
	output babbage.BabbageTransactionOutput
}

// The Babbage decoder selects the compact array form with a private flag.
// Set it once with [enterprise key address, 0], then discard the sample data.
var compactWalletOutput = func() babbage.BabbageTransactionOutput {
	wire := [33]byte{0x82, 0x58, 29, common.AddressTypeKeyNone<<4 | common.AddressNetworkMainnet}
	var out babbage.BabbageTransactionOutput
	if err := out.UnmarshalCBOR(wire[:]); err != nil {
		panic(err)
	}
	out.SetCborReference(nil)
	out.OutputAddress = common.Address{}
	return out
}()

func addWalletOutput(tx *ledger.Tx, addr common.Address, coins uint64, assets walletAssets, datum *common.Datum) error {
	out := compactWalletOutput
	if datum != nil {
		opt, err := apollo.NewDatumOptionInline(datum)
		if err != nil {
			return err
		}
		out = babbage.BabbageTransactionOutput{DatumOption: opt}
	}
	out.OutputAddress = addr
	out.OutputAmount = mary.MaryTransactionOutputValue{Amount: coins}
	if len(assets) > 0 {
		a := common.NewMultiAsset(assets)
		out.OutputAmount.Assets = &a
	}
	tx.AddPayment(&walletPayment{output: out})
	return nil
}

func (p *walletPayment) ToTxOut() (common.TransactionOutput, error) { return &p.output, nil }

func (p *walletPayment) ToValue() (apollo.Value, error) {
	return apollo.NewValue(p.output.OutputAmount.Amount, p.output.OutputAmount.Assets), nil
}

func (p *walletPayment) ClonePayment() (apollo.PaymentI, error) {
	copy := *p
	return &copy, nil
}

func (p *walletPayment) EnsureMinUTXO(chain backend.ChainContext) error {
	params, err := chain.ProtocolParams()
	if err != nil {
		return err
	}
	// Raising the lovelace can increase the CBOR width of the amount.
	coinsPerByte := params.CoinsPerUtxoByteValue()
	for {
		n, err := apollo.MinLovelacePostAlonzo(&p.output, coinsPerByte)
		if err != nil {
			return err
		}
		if p.output.OutputAmount.Amount >= uint64(n) {
			return nil
		}
		p.output.OutputAmount.Amount = uint64(n)
	}
}
