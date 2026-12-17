package wallet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
)

const (
	maxMetadataLevels = 63
	maxMetadataText   = 64
	maxWalletTxBytes  = 16_384
)

func attachWalletMetadata(tx *ledger.Tx, raw string) error {
	if raw == "" {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	reader := walletMetadataReader{decoder: d, remaining: maxWalletTxBytes}
	value, err := reader.read(0)
	if err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errWalletMetadataJSON
	}
	tx.SetShelleyMetadata(map[uint64]any{674: value})
	return nil
}

var errWalletMetadataJSON = errors.New("The metadata is not valid JSON.")

type walletMetadataReader struct {
	decoder   *json.Decoder
	remaining int
}

// Check the lower bound on encoded size as we read. The transaction builder
// checks the actual CBOR size once it has the inputs, change and metadata.
func (r *walletMetadataReader) count(n int) error {
	r.remaining -= n
	if r.remaining < 0 {
		return fmt.Errorf("The metadata needs more than %d bytes, and a transaction has at most %d.", maxWalletTxBytes, maxWalletTxBytes)
	}
	return nil
}

func (r *walletMetadataReader) text(value string) (common.MetaText, error) {
	length := utf16Length(value)
	if length > maxMetadataText {
		return common.MetaText{}, fmt.Errorf("The metadata has a text of %d characters, and a text of metadata has at most %d.", length, maxMetadataText)
	}
	if len(value) > maxMetadataText {
		return common.MetaText{}, fmt.Errorf("The metadata has a text of %d bytes, and a text of metadata has at most %d bytes.", len(value), maxMetadataText)
	}
	return common.MetaText{Value: value}, r.count(1 + length)
}

func (r *walletMetadataReader) read(depth int) (common.TransactionMetadatum, error) {
	token, err := r.decoder.Token()
	if err != nil {
		return nil, errWalletMetadataJSON
	}
	if text, ok := token.(string); ok {
		return r.text(text)
	}
	if err := r.count(1); err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case json.Number:
		// JSON.parse in the TS builder reads numbers as IEEE doubles first.
		n, _ := v.Float64()
		if math.Abs(n) >= 0x1p64 || math.Trunc(n) != n {
			return nil, fmt.Errorf("The metadata has the number %s, and a number of metadata is a whole number between -2^64 and 2^64.", walletNumber(n))
		}
		b := new(big.Int).SetUint64(uint64(math.Abs(n)))
		if n < 0 {
			b.Neg(b)
		}
		return common.MetaInt{Value: b}, nil
	case json.Delim:
		if depth >= maxMetadataLevels {
			return nil, fmt.Errorf("The metadata has more than %d levels of lists and maps.", maxMetadataLevels)
		}
		return r.collection(v, depth+1)
	case nil, bool:
		value := "null"
		if v != nil {
			value = fmt.Sprint(v)
		}
		return nil, fmt.Errorf("The metadata has the value %s, and a value of metadata is a text, a number, a list or a map.", value)
	default:
		return nil, errWalletMetadataJSON
	}
}

func (r *walletMetadataReader) collection(open json.Delim, depth int) (common.TransactionMetadatum, error) {
	var out common.TransactionMetadatum
	var close json.Delim
	switch open {
	case '[':
		values := []common.TransactionMetadatum{}
		for r.decoder.More() {
			value, err := r.read(depth)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		out, close = common.MetaList{Items: values}, ']'
	case '{':
		var entries []common.MetaPair
		indexes := make(map[string]int)
		for r.decoder.More() {
			token, err := r.decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return nil, errWalletMetadataJSON
			}
			label, err := r.text(key)
			if err != nil {
				return nil, err
			}
			value, err := r.read(depth)
			if err != nil {
				return nil, err
			}
			if i, seen := indexes[key]; seen {
				entries[i].Value = value
			} else {
				indexes[key] = len(entries)
				entries = append(entries, common.MetaPair{Key: label, Value: value})
			}
		}
		out, close = common.MetaMap{Pairs: entries}, '}'
	default:
		return nil, errWalletMetadataJSON
	}
	if token, err := r.decoder.Token(); err != nil || token != close {
		return nil, errWalletMetadataJSON
	}
	return out, nil
}
