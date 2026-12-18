package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	fxcbor "github.com/fxamacker/cbor/v2"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const maxContractPartHex = 2 * maxWalletTxBytes

func checkContractPartSize(text, field string) error {
	if len(text) > maxContractPartHex {
		if n := utf16Length(text); n > maxContractPartHex {
			return fmt.Errorf("%s has %d hex characters, and the most is %d (a transaction has at most 16,384 bytes).", field, n, maxContractPartHex)
		}
	}
	return nil
}

// scriptByteString accepts one definite CBOR byte string and nothing after it.
// Do not decode Flat bytes as CBOR.
func scriptByteString(raw []byte) ([]byte, bool) {
	if len(raw) == 0 || raw[0]>>5 != 2 {
		return nil, false
	}
	n, head := uint64(raw[0]&31), 1
	if n >= 24 {
		if n > 27 {
			return nil, false
		}
		head += 1 << (n - 24)
		if len(raw) < head {
			return nil, false
		}
		n = 0
		for _, b := range raw[1:head] {
			n = n<<8 | uint64(b)
		}
	}
	if n != uint64(len(raw)-head) {
		return nil, false
	}
	return raw[head:], true
}

func walletScript(text, kind string) (common.Script, error) {
	if err := checkContractPartSize(text, "scriptCbor"); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(text)
	if err != nil || len(raw) == 0 {
		return nil, errors.New("scriptCbor is not hex of whole bytes.")
	}
	payload, ok := scriptByteString(raw)
	if !ok {
		return nil, errors.New("scriptCbor is not one CBOR byte string: the text must be the head of a byte string of definite length and then exactly that many bytes.")
	}
	if len(payload) == 0 {
		return nil, errors.New("scriptCbor holds no script bytes.")
	}
	major := payload[0] >> 5
	if major >= 4 && major <= 6 {
		return nil, errors.New("scriptCbor holds script bytes that start like an array, a map or a tag.")
	}
	// The ledger hashes one CBOR byte string of Flat. A second wrapper may
	// be present in caller input (Lucid's applyDoubleCborEncoding format).
	if _, wrapped := scriptByteString(payload); wrapped {
		raw = payload
	}
	switch kind {
	case "PlutusV1":
		return common.PlutusV1Script(raw), nil
	case "PlutusV2":
		return common.PlutusV2Script(raw), nil
	case "PlutusV3":
		return common.PlutusV3Script(raw), nil
	default:
		return nil, fmt.Errorf("Invalid script type: %s", kind)
	}
}

func walletDatum(text *string, field string) (common.Datum, error) {
	if text == nil {
		return ledger.Datum([]byte{0xd8, 0x79, 0x80}) // Data.void()
	}
	if err := checkContractPartSize(*text, field); err != nil {
		return common.Datum{}, err
	}
	raw, err := hex.DecodeString(*text)
	if err != nil {
		return common.Datum{}, fmt.Errorf("%s is not hex of whole bytes.", field)
	}
	datum, err := ledger.Datum(raw)
	if err != nil {
		var depth *fxcbor.MaxNestedLevelError
		if errors.As(err, &depth) {
			return common.Datum{}, fmt.Errorf("%s is nested deeper than 64 levels.", field)
		}
		return common.Datum{}, fmt.Errorf("%s is not well-formed CBOR: %v.", field, err)
	}
	return datum, nil
}

type contractWallet struct {
	buildWallet
	Script   string   `json:"scriptCbor"`
	Kind     string   `json:"scriptType"`
	Lovelace *float64 `json:"lovelaceAmount"`
}

func (p contractWallet) validator() (common.Script, common.ScriptHash, common.Address, error) {
	script, err := walletScript(p.Script, p.Kind)
	if err != nil {
		return nil, common.ScriptHash{}, common.Address{}, err
	}
	hash := script.Hash()
	addr, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, hash[:], nil)
	return script, hash, addr, err
}

func (p contractWallet) lockedLovelace() float64 {
	if p.Lovelace != nil {
		return *p.Lovelace
	}
	return defaultOutputLovelace
}

type deployBuildInput struct {
	contractWallet
	Datum *string `json:"initialDatum"`
}

func deployContract(_ context.Context, chain *ledger.Chain, p deployBuildInput) (string, error) {
	_, hash, addr, err := p.validator()
	if err != nil {
		return "", err
	}
	b, err := lockContract(chain, addr, p.Datum, "initialDatum", p.lockedLovelace(), nil)
	if err != nil {
		return "", err
	}
	address, scriptHash := addr.String(), hash.String()
	head := fmt.Sprintf("# Unsigned Contract Deployment Built\n\n**Script Address:** %s\n**Script Hash:** %s\n**Script Type:** %s\n**Estimated Fee:** %s AP3X\n**Tx Hash:** %s",
		address, scriptHash, p.Kind, render.Units(b.Fee), b.Hash)
	return walletBuildText(head, b, chain, false,
		"Sign locally with vector_signer_sign, broadcast with vector_submit_transaction, then confirm with vector_await_transaction { txHash }. Once confirmed, use vector_build_interact_contract to interact with the deployed contract.",
		walletBuildDetails{ScriptAddress: address, ScriptHash: scriptHash, ScriptType: p.Kind})
}

type contractOutRef struct {
	Hash  string  `json:"txHash"`
	Index float64 `json:"outputIndex"`
}

type interactBuildInput struct {
	contractWallet
	Action   string            `json:"action"`
	Redeemer *string           `json:"redeemer"`
	Datum    *string           `json:"datum"`
	Ref      *contractOutRef   `json:"utxoRef"`
	Assets   map[string]string `json:"assets"`
}

func interactContract(ctx context.Context, chain *ledger.Chain, p interactBuildInput) (string, error) {
	script, _, addr, err := p.validator()
	if err != nil {
		return "", err
	}
	address := addr.String()
	var b ledger.Build
	var verb string
	switch p.Action {
	case "lock":
		verb = "locks AP3X at"
		b, err = lockContract(chain, addr, p.Datum, "datum", p.lockedLovelace(), p.Assets)
	case "spend":
		verb = "collects from"
		b, err = spendContract(ctx, chain, script, address, p.Ref, p.Redeemer)
	default:
		return "", fmt.Errorf("Invalid action: %s - expected 'lock' or 'spend'", p.Action)
	}
	if err != nil {
		return "", err
	}
	head := fmt.Sprintf("# Unsigned Contract Interaction Built\n\n**Action:** %s (%s the script address)\n**Script Address:** %s\n**Estimated Fee:** %s AP3X\n**Tx Hash:** %s",
		p.Action, verb, address, render.Units(b.Fee), b.Hash)
	return walletBuildText(head, b, chain, p.Action == "spend",
		"Sign locally with vector_signer_sign { txCbor }, then broadcast with vector_submit_transaction { signedTxCbor }, then confirm with vector_await_transaction { txHash }.",
		walletBuildDetails{Action: p.Action, ScriptAddress: address})
}

func lockContract(chain *ledger.Chain, addr common.Address, text *string, field string, lovelace float64, assets map[string]string) (ledger.Build, error) {
	datum, err := walletDatum(text, field)
	if err != nil {
		return ledger.Build{}, err
	}
	coins, units, err := walletOutputAmount(lovelace, assets)
	if err != nil {
		return ledger.Build{}, err
	}
	tx, err := chain.NewTx()
	if err != nil {
		return ledger.Build{}, err
	}
	if err := addWalletOutput(tx, addr, coins, units, &datum); err != nil {
		return ledger.Build{}, err
	}
	return ledger.Finish(tx, 0)
}

func spendContract(ctx context.Context, chain *ledger.Chain, script common.Script, addr string, ref *contractOutRef, text *string) (ledger.Build, error) {
	var utxos []common.Utxo
	var err error
	var target string
	if ref == nil {
		utxos, err = chain.Node.UTxOs(ctx, addr)
	} else {
		if ref.Index < 0 || ref.Index > math.MaxUint32 || math.Trunc(ref.Index) != ref.Index || len(ref.Hash) != 64 || !isWalletHex(ref.Hash) {
			return ledger.Build{}, errors.New("Invalid UTxO reference: expected 64 hex characters and an unsigned output index.")
		}
		target = fmt.Sprintf("%s#%d", strings.ToLower(ref.Hash), uint32(ref.Index))
		utxos, err = chain.Node.ByRef(ctx, []string{target})
	}
	if err != nil {
		return ledger.Build{}, err
	}
	if len(utxos) == 0 {
		return ledger.Build{}, fmt.Errorf("No UTxOs found at script address %s", addr)
	}
	// Each input needs at least 36 CBOR bytes, even before the witnesses.
	if len(utxos) > chain.Params.MaxTxSize/36 {
		return ledger.Build{}, errors.New("The script has too many UTxOs to spend in one transaction. Select a UTxO with utxoRef.")
	}
	for _, u := range utxos {
		if u.Output.Address().String() != addr {
			return ledger.Build{}, fmt.Errorf("UTxO %s is not at script address %s", ledger.Ref(u), addr)
		}
		if ref != nil && ledger.Ref(u) != target {
			return ledger.Build{}, errors.New("The node returned a different UTxO than the requested reference.")
		}
	}
	redeemer, err := walletDatum(text, "redeemer")
	if err != nil {
		return ledger.Build{}, err
	}
	key, err := chain.WalletKey()
	if err != nil {
		return ledger.Build{}, err
	}
	// There is no validity interval. Evaluation does not convert any slot.
	chain.FallbackToNodeEvaluation = true
	tx, err := chain.NewTx()
	if err != nil {
		return ledger.Build{}, err
	}
	tx.AttachScript(script).AddRequiredSigner(key)
	var datums map[common.DatumHash]bool
	for _, u := range utxos {
		tx.Spend(u, redeemer)
		// The ledger also reports the digest of an inline datum as a hash.
		if u.Output.Datum() != nil {
			continue
		}
		if h := u.Output.DatumHash(); h != nil && !datums[*h] {
			datum, err := fetchContractDatum(ctx, chain.Node, *h)
			if err != nil {
				return ledger.Build{}, err
			}
			tx.AddDatum(&datum)
			if datums == nil {
				datums = make(map[common.DatumHash]bool)
			}
			datums[*h] = true
		}
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return ledger.Build{}, err
	}
	for i := range b.Outputs {
		if b.Outputs[i].OutputAmount.Amount > 0 {
			return b, nil
		}
	}
	return ledger.Build{}, errors.New("The contract spend has no payout to the wallet.")
}

func fetchContractDatum(ctx context.Context, c *provider.Client, hash common.DatumHash) (common.Datum, error) {
	var rows []struct {
		Bytes string `json:"bytes"`
	}
	text := hash.String()
	if err := c.Koios(ctx, "datum_info", map[string][]string{"_datum_hashes": {text}}, &rows); err != nil || len(rows) == 0 || rows[0].Bytes == "" {
		return common.Datum{}, fmt.Errorf("Datum not found for hash: %s. Datum lookups require Koios indexer.", text)
	}
	datum, err := walletDatum(&rows[0].Bytes, "The datum of the hash "+text)
	if err != nil {
		return common.Datum{}, err
	}
	if datum.Hash() != hash {
		return common.Datum{}, fmt.Errorf("Datum bytes do not match the hash: %s.", text)
	}
	return datum, nil
}
