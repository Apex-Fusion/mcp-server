package provider

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	fxcbor "github.com/fxamacker/cbor/v2"
)

const utxoMethod = "queryLedgerState/utxo"

// UTxOs returns the unspent outputs at address.
func (c *Client) UTxOs(ctx context.Context, address string) ([]common.Utxo, error) {
	return c.utxos(ctx, struct {
		Addresses []string `json:"addresses"`
	}{Addresses: []string{address}})
}

// ByRef returns the unspent outputs among the given canonical references.
func (c *Client) ByRef(ctx context.Context, refs []string) ([]common.Utxo, error) {
	if len(refs) == 0 {
		return []common.Utxo{}, nil
	}
	type outputRef struct {
		Transaction wireTxID `json:"transaction"`
		Index       uint32   `json:"index"`
	}
	query := make([]outputRef, len(refs))
	for i, ref := range refs {
		hash, index, ok := strings.Cut(ref, "#")
		n, err := strconv.ParseUint(index, 10, 32)
		var id common.Blake2b256
		if !ok || err != nil || strconv.FormatUint(n, 10) != index || strings.ToLower(hash) != hash || id.UnmarshalText([]byte(hash)) != nil {
			return nil, fmt.Errorf("invalid output reference at index %d", i)
		}
		query[i] = outputRef{Transaction: wireTxID{ID: hash}, Index: uint32(n)}
	}
	return c.utxos(ctx, struct {
		OutputReferences []outputRef `json:"outputReferences"`
	}{OutputReferences: query})
}

type wireTxID struct {
	ID string `json:"id"`
}

type wireOutput struct {
	Address   string          `json:"address"`
	Value     json.RawMessage `json:"value"`
	Amount    json.RawMessage `json:"amount"`
	Datum     json.RawMessage `json:"datum"`
	DatumHash string          `json:"datumHash"`
	Script    *wireScript     `json:"script"`
}

type wireUTxO struct {
	wireOutput
	Transaction wireTxID    `json:"transaction"`
	Index       *uint32     `json:"index"`
	TxID        string      `json:"txId"`
	OutputIndex *uint32     `json:"outputIndex"`
	Output      *wireOutput `json:"output"`
}

func (c *Client) utxos(ctx context.Context, params any) ([]common.Utxo, error) {
	rows, err := rpc[[]wireUTxO](ctx, c, utxoMethod, params)
	if err != nil {
		return nil, err
	}
	utxos := make([]common.Utxo, len(rows))
	for i, row := range rows {
		u, err := row.utxo()
		if err != nil {
			observe.Fail(ctx)
			return nil, fmt.Errorf("%s: output %d: %w", ogmiosOperation(utxoMethod), i, err)
		}
		utxos[i] = u
	}
	return utxos, nil
}

func (w wireUTxO) utxo() (common.Utxo, error) {
	hash, index := w.Transaction.ID, w.Index
	if hash == "" {
		hash = w.TxID
	}
	if index == nil {
		index = w.OutputIndex
	}
	var id common.Blake2b256
	if index == nil || id.UnmarshalText([]byte(hash)) != nil {
		return common.Utxo{}, errors.New("invalid output reference")
	}

	out := &w.wireOutput
	if w.Output != nil {
		out = w.Output
	}
	addr, err := common.NewAddress(out.Address)
	if err != nil || common.CheckAddressFullyConsumed(addr) != nil {
		return common.Utxo{}, errors.New("invalid address")
	}
	rawValue := out.Value
	if len(rawValue) == 0 || string(rawValue) == "null" {
		rawValue = out.Amount
	}
	value, err := outputValue(rawValue)
	if err != nil {
		return common.Utxo{}, err
	}
	datum, err := datumOption(out.Datum, out.DatumHash)
	if err != nil {
		return common.Utxo{}, err
	}
	script, err := out.Script.scriptRef()
	if err != nil {
		return common.Utxo{}, err
	}
	return common.Utxo{
		Id: shelley.ShelleyTransactionInput{TxId: id, OutputIndex: *index},
		Output: &babbage.BabbageTransactionOutput{
			OutputAddress: addr, OutputAmount: value, DatumOption: datum, TxOutScriptRef: script,
		},
	}, nil
}

func outputValue(raw json.RawMessage) (mary.MaryTransactionOutputValue, error) {
	var output mary.MaryTransactionOutputValue
	var coins lovelace
	if len(raw) == 0 {
		return output, errors.New("no output value")
	}
	if raw[0] != '{' {
		if err := coins.UnmarshalJSON(raw); err != nil {
			return output, err
		}
		output.Amount = uint64(coins)
		return output, nil
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return output, errors.New("invalid output value")
	}
	coinRaw := parts["ada"]
	if len(coinRaw) == 0 || string(coinRaw) == "null" {
		coinRaw = parts["coins"]
	}
	if len(coinRaw) == 0 || string(coinRaw) == "null" {
		coinRaw = parts["lovelace"]
	}
	if err := coins.UnmarshalJSON(coinRaw); err != nil {
		return output, err
	}
	output.Amount = uint64(coins)

	var sums outputAssets
	for key, raw := range parts {
		var err error
		switch key {
		case "ada", "coins", "lovelace":
			continue
		case "assets":
			err = sums.addLegacy(raw)
		default:
			err = sums.addPolicy(key, raw)
		}
		if err != nil {
			return output, err
		}
	}
	if sums != nil {
		assets := common.NewMultiAsset(map[common.Blake2b224]map[cbor.ByteString]*big.Int(sums))
		output.Assets = &assets
	}
	return output, nil
}

type outputAssets map[common.Blake2b224]map[cbor.ByteString]*big.Int

// Legacy amounts put their tokens under assets. Their keys can be policy
// maps or full asset IDs, with a dot before the name in old Ogmios replies.
func (a *outputAssets) addLegacy(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return errors.New("invalid assets")
	}
	for unit, value := range fields {
		if value[0] == '{' {
			if err := a.addPolicy(unit, value); err != nil {
				return err
			}
			continue
		}
		id, name, split := strings.Cut(unit, ".")
		if width := 2 * common.Blake2b224Size; !split && len(unit) > width {
			id, name = unit[:width], unit[width:]
		}
		var policy common.Blake2b224
		if policy.UnmarshalText([]byte(id)) != nil {
			return errors.New("invalid asset policy ID")
		}
		var amount json.Number
		if json.Unmarshal(value, &amount) != nil {
			return errors.New("invalid asset quantity")
		}
		if err := addAsset(a.forPolicy(policy, 1), name, amount); err != nil {
			return err
		}
	}
	return nil
}

func (a *outputAssets) addPolicy(key string, raw json.RawMessage) error {
	var policy common.Blake2b224
	if policy.UnmarshalText([]byte(key)) != nil {
		return errors.New("invalid asset policy ID")
	}
	var amounts map[string]json.Number
	if err := json.Unmarshal(raw, &amounts); err != nil || amounts == nil {
		return errors.New("invalid policy assets")
	}
	if len(amounts) == 0 {
		return nil
	}
	assets := a.forPolicy(policy, len(amounts))
	for name, amount := range amounts {
		if err := addAsset(assets, name, amount); err != nil {
			return err
		}
	}
	return nil
}

func (a *outputAssets) forPolicy(policy common.Blake2b224, size int) map[cbor.ByteString]*big.Int {
	if *a == nil {
		*a = make(outputAssets)
	}
	assets := (*a)[policy]
	if assets == nil {
		assets = make(map[cbor.ByteString]*big.Int, size)
		(*a)[policy] = assets
	}
	return assets
}

func addAsset(assets map[cbor.ByteString]*big.Int, hexName string, amount json.Number) error {
	if len(hexName) > 64 {
		return errors.New("invalid asset name")
	}
	name, err := hex.DecodeString(hexName)
	if err != nil {
		return errors.New("invalid asset name")
	}
	qty, ok := new(big.Int).SetString(amount.String(), 10)
	if !ok || qty.Sign() < 0 {
		return errors.New("invalid asset quantity")
	}
	key := cbor.NewByteString(name)
	if _, exists := assets[key]; exists {
		return errors.New("duplicate asset in output value")
	}
	assets[key] = qty
	return nil
}

// Apply the same 64-level bound as the TS provider before passing datum CBOR
// to the ledger decoder. Leave the output in the list if its datum is unreadable.
var datumCBOR = func() fxcbor.DecMode {
	mode, err := (fxcbor.DecOptions{MaxNestedLevels: 64}).DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

func datumOption(raw json.RawMessage, hash string) (*babbage.BabbageTransactionOutputDatumOption, error) {
	var inline string
	if len(raw) > 0 {
		if raw[0] == '"' {
			_ = json.Unmarshal(raw, &inline)
		} else if raw[0] == '{' {
			var datum struct {
				Hash  string `json:"hash"`
				Value string `json:"value"`
				Bytes string `json:"bytes"`
			}
			if json.Unmarshal(raw, &datum) == nil {
				switch {
				case datum.Hash != "":
					hash = datum.Hash
				case datum.Value != "":
					inline = datum.Value
				default:
					inline = datum.Bytes
				}
			}
		}
	}
	if inline != "" {
		if bytes, err := hex.DecodeString(inline); err == nil && datumCBOR.Wellformed(bytes) == nil {
			if opt, err := newDatumOption(babbage.DatumOptionTypeData, cbor.Tag{Number: cbor.CborTagCbor, Content: bytes}); err == nil {
				return opt, nil
			}
		}
	}
	if hash == "" {
		return nil, nil
	}
	var digest common.Blake2b256
	if digest.UnmarshalText([]byte(hash)) != nil {
		return nil, errors.New("invalid datum hash")
	}
	return newDatumOption(babbage.DatumOptionTypeHash, digest)
}

func newDatumOption(variant uint, content any) (*babbage.BabbageTransactionOutputDatumOption, error) {
	encoded, err := cbor.Encode([]any{variant, content})
	if err != nil {
		return nil, err
	}
	option := new(babbage.BabbageTransactionOutputDatumOption)
	if err := option.UnmarshalCBOR(encoded); err != nil {
		return nil, err
	}
	return option, nil
}

type wireScript struct {
	Language string          `json:"language"`
	CBOR     string          `json:"cbor"`
	V1       string          `json:"plutus:v1"`
	V2       string          `json:"plutus:v2"`
	V3       string          `json:"plutus:v3"`
	Native   json.RawMessage `json:"native"`
	JSON     json.RawMessage `json:"json"`
	Hash     string          `json:"hash"`
}

func (w *wireScript) scriptRef() (*common.ScriptRef, error) {
	if w == nil {
		return nil, nil
	}
	language, src := w.Language, w.CBOR
	if src == "" {
		switch {
		case w.V2 != "":
			language, src = "plutus:v2", w.V2
		case w.V1 != "":
			language, src = "plutus:v1", w.V1
		case w.V3 != "":
			language, src = "plutus:v3", w.V3
		case language == "native" || len(w.Native) != 0:
			raw := w.JSON
			if len(raw) == 0 || string(raw) == "null" {
				raw = w.Native
			}
			return nativeScriptRefFromJSON(raw, w.Hash)
		default:
			return nil, errors.New("no reference script CBOR")
		}
	}
	data, err := hex.DecodeString(src)
	if err != nil {
		return nil, errors.New("invalid reference script hex")
	}
	if language == "native" {
		return nativeScriptRef(data, false, "")
	}
	if len(data) == 0 || data[0]&cbor.CborTypeMask != cbor.CborTypeByteString || datumCBOR.Wellformed(data) != nil {
		return nil, errors.New("invalid reference script CBOR wrapper")
	}
	// The ledger hashes the version byte followed by these bytes, including
	// their single CBOR bytestring wrapper. Do not unwrap or re-encode them.
	switch language {
	case "plutus:v1":
		return &common.ScriptRef{Type: common.ScriptRefTypePlutusV1, Script: common.PlutusV1Script(data)}, nil
	case "plutus:v2":
		return &common.ScriptRef{Type: common.ScriptRefTypePlutusV2, Script: common.PlutusV2Script(data)}, nil
	case "plutus:v3":
		return &common.ScriptRef{Type: common.ScriptRefTypePlutusV3, Script: common.PlutusV3Script(data)}, nil
	default:
		return nil, errors.New("unsupported reference script language")
	}
}
