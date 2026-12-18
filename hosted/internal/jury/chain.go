package jury

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

func did(id string) string { return "did:vector:" + id }

func agentRecords(ctx context.Context, c *provider.Client, identityHash, id, what string) ([]identity.Entry, error) {
	addr, err := scriptAddress(identityHash)
	if err != nil {
		return nil, err
	}
	const maxDepth = 4
	entries := make([]identity.Entry, 0, 1)
	for next := id; next != ""; {
		if len(entries) > maxDepth {
			return nil, fmt.Errorf("The lineage of %s is deeper than %d levels.", did(id), maxDepth)
		}
		u, err := ledger.FindToken(ctx, c, addr, identityHash, next)
		if err != nil {
			return nil, err
		}
		if u == nil {
			if len(entries) == 0 {
				return nil, fmt.Errorf("No record for %s (the %s) in the identity registry: the identifier is not registered, or the record is not confirmed yet.", did(next), what)
			}
			return nil, fmt.Errorf("The record of %s, an ancestor of %s, is missing.", did(next), did(id))
		}
		datum := u.Output.Datum()
		if datum == nil {
			return nil, fmt.Errorf("The record of %s (%s) has no inline datum.", did(next), ledger.Ref(*u))
		}
		record, err := identity.Decode(datum.Cbor())
		if err != nil {
			return nil, fmt.Errorf("The record of %s does not decode: %w", did(next), err)
		}
		entries = append(entries, identity.Entry{ID: next, UTxO: *u, Record: record})
		if record.Lineage.Type != "Subagent" {
			break
		}
		next = record.Lineage.Parent
	}
	return entries, nil
}

func identityRefusal(entries []identity.Entry, key string, lo, hi int64, independent bool) string {
	self := entries[0]
	if independent && self.Record.Lineage.Type != "Root" {
		return did(self.ID) + " is a subagent; the jury takes only independent agents (lineage roots)"
	}
	status, err := identity.Effective(self.Record, identity.ByID(entries[1:]), lo, hi)
	if err != nil {
		return fmt.Sprintf("the status of %s cannot be found: %s", did(self.ID), err)
	}
	if status != "Active" {
		return fmt.Sprintf("%s is %s over the validity window (the record must be Active, with an Accountable Party that covers the window)", did(self.ID), status)
	}
	if identity.KeyHash(self.Record.Controller) != key && !identity.ActiveKey(self.Record, key, 8) {
		return fmt.Sprintf("the key %s is neither the controller of %s nor a listed key of it with the transaction purpose", key, did(self.ID))
	}
	return ""
}

type bound struct {
	At  int64
	Why string
}

// windowWithin keeps both bounds on whole seconds, on the permitted side of
// the action's window. The node rejects an action that is not valid now.
func windowWithin(now int64, minutes int, notBefore, notAfter *bound) (int64, int64, error) {
	lo, hi, err := ledger.WindowAt(now, minutes)
	if err != nil {
		return 0, 0, err
	}
	second := now - now%1000
	if notBefore != nil {
		at := (notBefore.At + 999) / 1000 * 1000
		if at > second {
			return 0, 0, fmt.Errorf("Too early: %s (%s). Build again after that time.", notBefore.Why, render.ISO(at))
		}
		lo = max(lo, at)
	}
	if notAfter != nil {
		at := notAfter.At / 1000 * 1000
		if at <= second {
			return 0, 0, fmt.Errorf("Too late: %s (%s).", notAfter.Why, render.ISO(at))
		}
		hi = min(hi, at)
	}
	return lo, hi, nil
}

func ledgerOrder(a, b common.TransactionInput) int {
	x, y := a.Id(), b.Id()
	if n := bytes.Compare(x[:], y[:]); n != 0 {
		return n
	}
	return cmp.Compare(a.Index(), b.Index())
}

func module1Collateral(utxos []common.Utxo) *common.Utxo {
	var collateral *common.Utxo
	var least uint64
	for i, u := range utxos {
		if u.Output.Assets() != nil {
			continue
		}
		n := u.Output.Amount().Uint64()
		if n >= 5_000_000 && (collateral == nil || n < least) {
			collateral, least = &utxos[i], n
		}
	}
	return collateral
}

// The seed reservation is independent of the actual collateral selection.
// The TypeScript builder leaves out the smallest pure output of at least
// 5 AP3X even if it cannot give a legal collateral return.
//
// Module-1 mints from the first input in ledger order. Select the same
// wallet inputs before the build so coin selection cannot change that seed.
func module1Inputs(utxos []common.Utxo, need int64) []common.Utxo {
	collateral := module1Collateral(utxos)
	selected := make([]common.Utxo, 0, len(utxos))
	var remaining int64
	for i, u := range utxos {
		if &utxos[i] == collateral {
			continue
		}
		selected = append(selected, u)
		if remaining < need {
			remaining += min(u.Output.Amount().Int64(), need-remaining)
		}
	}
	if collateral != nil && (len(selected) == 0 || remaining < need) {
		selected = append(selected, *collateral)
	}
	slices.SortFunc(selected, func(a, b common.Utxo) int { return ledgerOrder(a.Id, b.Id) })
	return selected
}

func builtTransaction(txCBOR string) (*conway.ConwayTransaction, error) {
	raw, err := hex.DecodeString(txCBOR)
	if err != nil {
		return nil, err
	}
	return conway.NewConwayTransactionFromCbor(raw)
}

func firstInput(txCBOR string) (string, error) {
	tx, err := builtTransaction(txCBOR)
	if err != nil {
		return "", err
	}
	inputs := tx.Inputs()
	if len(inputs) == 0 {
		return "", errors.New("The built transaction has no input.")
	}
	in := slices.MinFunc(inputs, ledgerOrder)
	return fmt.Sprintf("%s#%d", in.Id(), in.Index()), nil
}

func outputIndex(txCBOR, address, policy, name string) (int, error) {
	tx, err := builtTransaction(txCBOR)
	if err != nil {
		return 0, err
	}
	return outputIndexOf(tx.Outputs(), address, policy, name)
}

func outputIndexOf(outputs []common.TransactionOutput, address, policy, name string) (int, error) {
	var h common.Blake2b224
	if err := h.UnmarshalText([]byte(policy)); err != nil {
		return 0, err
	}
	n, err := hex.DecodeString(name)
	if err != nil {
		return 0, err
	}
	for i, o := range outputs {
		a := o.Assets()
		if a == nil || o.Address().String() != address {
			continue
		}
		if q := a.Asset(h, n); q != nil && q.Sign() > 0 {
			return i, nil
		}
	}
	return 0, errors.New("The built transaction has no output that holds the record token; nothing is returned.")
}

func policyToken(u common.Utxo, policy common.Blake2b224) string {
	a := u.Output.Assets()
	if a == nil {
		return ""
	}
	names := a.Assets(policy)
	if len(names) != 1 {
		return ""
	}
	q := a.Asset(policy, names[0])
	if !q.IsInt64() || q.Int64() != 1 {
		return ""
	}
	return hex.EncodeToString(names[0])
}

func tokenAtScript(u common.Utxo, hash string) string {
	var h common.Blake2b224
	if h.UnmarshalText([]byte(hash)) != nil {
		return ""
	}
	return scriptToken(u, h)
}

func scriptToken(u common.Utxo, hash common.Blake2b224) string {
	a := u.Output.Address()
	switch a.Type() {
	case common.AddressTypeScriptKey, common.AddressTypeScriptScript, common.AddressTypeScriptPointer, common.AddressTypeScriptNone:
		if a.PaymentKeyHash() == hash {
			return policyToken(u, hash)
		}
	}
	return ""
}

// Koios is a hint for a token at a script with any stake credential. The
// node decides if it is still live and whether it holds the right token.
func findTokenOutputAtScript(ctx context.Context, c *provider.Client, hash, name string) (*common.Utxo, error) {
	if !tokenPattern.MatchString(name) {
		return nil, fmt.Errorf("%q is not a token name (64 lowercase hex characters).", name)
	}
	address, err := scriptAddress(hash)
	if err != nil {
		return nil, err
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(hash)); err != nil {
		return nil, err
	}
	var hint []struct {
		Hash  string  `json:"tx_hash"`
		Index *uint32 `json:"tx_index"`
	}
	if err := c.Koios(ctx, "asset_utxos", map[string]any{"_asset_list": [][]string{{hash, name}}}, &hint); err == nil && len(hint) > 0 && hint[0].Index != nil {
		ref := fmt.Sprintf("%s#%d", strings.ToLower(hint[0].Hash), *hint[0].Index)
		if canonicalRef(ref) != "" {
			rows, err := c.ByRef(ctx, []string{ref})
			if err != nil {
				return nil, err
			}
			for i, u := range rows {
				if ledger.Ref(u) == ref && scriptToken(u, policy) == name {
					return &rows[i], nil
				}
			}
		}
	}
	rows, err := c.UTxOs(ctx, address)
	if err != nil {
		return nil, err
	}
	for i, u := range rows {
		if scriptToken(u, policy) == name {
			return &rows[i], nil
		}
	}
	return nil, nil
}

func apexLovelace(amount json.Number) (int64, error) {
	n, err := amount.Float64()
	if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("Amount must be a finite number, got %s", amount)
	}
	if n < 0 {
		return 0, fmt.Errorf("Amount must not be negative, got %s", amount)
	}
	if n > 0 && n < 1e-6 || n > float64(math.MaxInt64)/1_000_000 {
		return 0, fmt.Errorf("Amount is out of range: %s", amount)
	}
	if n == 0 {
		return 0, nil
	}
	whole, frac, _ := strings.Cut(strconv.FormatFloat(n, 'f', -1, 64), ".")
	if len(frac) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", amount)
	}
	base, _ := strconv.ParseInt(whole, 10, 64)
	fraction, _ := strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
	if base > (math.MaxInt64-fraction)/1_000_000 {
		return 0, fmt.Errorf("Amount is out of range: %s", amount)
	}
	return base*1_000_000 + fraction, nil
}

func ada(n int64) string   { return render.Units(n) + " AP3X" }
func units(n int64) string { return strconv.FormatInt(n, 10) }

func juryPayment(address common.Address, policy, token string, amount int64, datum *common.Datum) *apollo.Payment {
	return &apollo.Payment{Receiver: address, Units: []apollo.Unit{apollo.NewUnit(policy, token, 1)}, Lovelace: amount, Datum: datum, IsInline: true}
}
