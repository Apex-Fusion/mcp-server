package provider

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// Reconstructed scripts keep the script and the value of the output for
// reads. Their CBOR is not proof of the original bytes or fee size.
type jsonNativeScript struct{ common.NativeScript }

// UnverifiedScriptBytes reports whether an output has a reference script that
// the node gave as JSON only, without a hash that verifies the reconstruction.
func UnverifiedScriptBytes(u common.Utxo) bool {
	_, ok := u.Output.ScriptRef().(jsonNativeScript)
	return ok
}

func nativeScriptRef(data []byte, fromJSON bool, hash string) (*common.ScriptRef, error) {
	var script common.NativeScript
	if _, err := cbor.DecodeExact(data, &script); err != nil {
		return nil, errors.New("invalid native reference script CBOR")
	}
	ref := &common.ScriptRef{Type: common.ScriptRefTypeNativeScript, Script: script}
	if fromJSON && (hash == "" || !strings.EqualFold(hash, script.Hash().String())) {
		ref.Script = jsonNativeScript{script}
	}
	return ref, nil
}

var errNativeJSON = errors.New("invalid native reference script JSON")

func nativeScriptRefFromJSON(raw json.RawMessage, hash string) (*common.ScriptRef, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var script any
	if dec.Decode(&script) != nil {
		return nil, errNativeJSON
	}
	item, err := nativeScriptItem(script, 0)
	if err != nil {
		return nil, err
	}
	data, err := cbor.Encode(item)
	if err != nil {
		return nil, errNativeJSON
	}
	return nativeScriptRef(data, true, hash)
}

// Ogmios emits clauses (clause/from). Legacy providers also use the
// cardano-cli form (type/keyHash/scripts) or compact native scripts.
func nativeScriptItem(value any, depth int) ([]any, error) {
	if depth >= 64 {
		return nil, errNativeJSON
	}
	if key, ok := value.(string); ok {
		return nativeSignature(key)
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, errNativeJSON
	}
	clause, _ := obj["clause"].(string)
	from, required, slot := obj["from"], obj["atLeast"], obj["slot"]
	if clause == "" {
		clause, _ = obj["type"].(string)
		from, required = obj["scripts"], obj["required"]
		if clause == "sig" {
			from = obj["keyHash"]
		}
		if clause == "" && len(obj) == 1 {
			for key, arg := range obj {
				from = arg
				switch key {
				case "signature", "all", "any":
					clause = key
				case "startsAt":
					clause, slot = "after", arg
				case "expiresAt":
					clause, slot = "before", arg
				default:
					clause, required = "some", json.Number(key)
				}
			}
		}
	}
	switch clause {
	case "signature", "sig":
		key, _ := from.(string)
		return nativeSignature(key)
	case "all", "any", "some", "atLeast":
		scripts, ok := from.([]any)
		if !ok {
			return nil, errNativeJSON
		}
		var threshold int64
		if clause == "some" || clause == "atLeast" {
			number, _ := required.(json.Number)
			var err error
			threshold, err = number.Int64()
			if err != nil {
				return nil, errNativeJSON
			}
		}
		children := make([]any, len(scripts))
		for i, child := range scripts {
			var err error
			children[i], err = nativeScriptItem(child, depth+1)
			if err != nil {
				return nil, err
			}
		}
		switch clause {
		case "all":
			return []any{1, children}, nil
		case "any":
			return []any{2, children}, nil
		default:
			return []any{3, threshold, children}, nil
		}
	case "after", "before":
		number, _ := slot.(json.Number)
		s, err := strconv.ParseUint(number.String(), 10, 64)
		if err != nil {
			return nil, errNativeJSON
		}
		if clause == "after" {
			return []any{4, s}, nil
		}
		return []any{5, s}, nil
	default:
		return nil, errNativeJSON
	}
}

func nativeSignature(key string) ([]any, error) {
	if len(key) != 2*common.Blake2b224Size {
		return nil, errNativeJSON
	}
	hash, err := hex.DecodeString(key)
	if err != nil {
		return nil, errNativeJSON
	}
	return []any{0, hash}, nil
}
