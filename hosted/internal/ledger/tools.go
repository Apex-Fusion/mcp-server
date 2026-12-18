package ledger

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const WalletRole = "wallet (inputs, fee and collateral)"

type Signer struct {
	KeyHash string   `json:"key_hash"`
	Roles   []string `json:"roles"`
}
type Signers []Signer

func (s *Signers) Add(hash, role string) {
	hash = strings.ToLower(hash)
	for i, row := range *s {
		if row.KeyHash == hash {
			if !slices.Contains(row.Roles, role) {
				(*s)[i].Roles = append(row.Roles, role)
			}
			return
		}
	}
	*s = append(*s, Signer{hash, []string{role}})
}
func WindowAt(nowMs int64, minutes int) (int64, int64, error) {
	if nowMs <= 0 || nowMs > 1<<53-1 {
		return 0, 0, errors.New("nowMs must be a whole number of POSIX milliseconds")
	}
	if minutes == 0 {
		minutes = 30
	}
	if minutes < 1 || minutes > 59 {
		return 0, 0, errors.New("valid_minutes must be a whole number from 1 to 59")
	}
	second := nowMs - nowMs%1000
	return second - 60000, second + int64(minutes)*60000, nil
}
func KeyHash(address string) (string, error) {
	if len(address) > 1024 {
		return "", fmt.Errorf("Invalid address: The text has %d characters, and an address has at most 1024. It starts with: %.40s", len(address), address)
	}
	a, err := common.NewAddress(address)
	if err != nil || common.CheckAddressFullyConsumed(a) != nil {
		return "", fmt.Errorf("Invalid address: No address type matched for: %s", address)
	}
	k, err := (&Chain{Address: a}).WalletKey()
	if err != nil {
		return "", err
	}
	return k.String(), nil
}

var identifierPattern = regexp.MustCompile(`^(?:did:vector:(?:agent:[a-f0-9]{56}:)?)?([a-f0-9]{64})$`)

// Trim matches String.prototype.trim on user-supplied text.
func Trim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
	})
}

func Identifier(did string) (string, error) {
	v := Trim(did)
	m := identifierPattern.FindStringSubmatch(v)
	if m == nil {
		return "", fmt.Errorf("%.120q is not a did:vector DID: expected did:vector:<64 lowercase hex> or did:vector:agent:<policy>:<64 lowercase hex>.", v)
	}
	return m[1], nil
}
func Ref(u common.Utxo) string { return fmt.Sprintf("%s#%d", u.Id.Id(), u.Id.Index()) }
func Reference(ctx context.Context, c *provider.Client, ref, hash string) (common.Utxo, error) {
	if ref == "" {
		return common.Utxo{}, errors.New("reference script is not configured")
	}
	us, err := c.ByRef(ctx, []string{ref})
	if err != nil {
		return common.Utxo{}, err
	}
	if len(us) != 1 || Ref(us[0]) != ref || us[0].Output.ScriptRef() == nil {
		return common.Utxo{}, fmt.Errorf("reference script %s not found", ref)
	}
	if us[0].Output.ScriptRef().Hash().String() != hash {
		return common.Utxo{}, fmt.Errorf("reference script %s does not match %s", ref, hash)
	}
	return us[0], nil
}
func FindToken(ctx context.Context, c *provider.Client, address, policy, name string) (*common.Utxo, error) {
	var ph common.Blake2b224
	if err := ph.UnmarshalText([]byte(policy)); err != nil {
		return nil, err
	}
	asset, err := hex.DecodeString(name)
	if err != nil {
		return nil, err
	}
	match := func(u common.Utxo) bool {
		a := u.Output.Assets()
		if a == nil || u.Output.Address().String() != address || len(a.Assets(ph)) != 1 {
			return false
		}
		q := a.Asset(ph, asset)
		return q != nil && q.IsInt64() && q.Int64() == 1
	}
	var hint []struct {
		Hash  string `json:"tx_hash"`
		Index uint32 `json:"tx_index"`
	}
	if err := c.Koios(ctx, "asset_utxos", map[string]any{"_asset_list": [][]string{{policy, name}}}, &hint); err == nil && len(hint) == 1 {
		us, err := c.ByRef(ctx, []string{fmt.Sprintf("%s#%d", hint[0].Hash, hint[0].Index)})
		if err != nil {
			return nil, err
		}
		if len(us) == 1 && match(us[0]) {
			return &us[0], nil
		}
	}
	us, err := c.UTxOs(ctx, address)
	if err != nil {
		return nil, err
	}
	for i, u := range us {
		if match(u) {
			return &us[i], nil
		}
	}
	return nil, nil
}
func Seed(wallet []common.Utxo) (common.Utxo, error) {
	if len(wallet) == 0 {
		return common.Utxo{}, errors.New("The wallet has no output to spend as the seed of the new identifier.")
	}
	best := wallet[0]
	for _, u := range wallet[1:] {
		pure, bestPure := u.Output.Assets() == nil, best.Output.Assets() == nil
		if (pure && !bestPure) || (pure == bestPure && u.Output.Amount().Cmp(best.Output.Amount()) > 0) {
			best = u
		}
	}
	return best, nil
}
func IdentifierFromSeed(u common.Utxo) string {
	d := plutus.Constr(0, plutus.Bytes(u.Id.Id().String()), plutus.Int(int64(u.Id.Index())))
	b, err := plutus.Encode(d)
	if err != nil {
		panic(err)
	}
	return common.Blake2b256Hash(b).String()
}
func Datum(raw []byte) (common.Datum, error) {
	var d common.Datum
	value, err := plutus.Decode(raw)
	if err != nil {
		return d, err
	}
	d.Data = value
	d.SetCbor(raw)
	return d, nil
}
func Dedup(inputs []common.Utxo) []common.Utxo {
	seen := map[evaluationInputKey]bool{}
	out := make([]common.Utxo, 0, len(inputs))
	for _, u := range inputs {
		k := evaluationKey(u.Id)
		if !seen[k] {
			out = append(out, u)
			seen[k] = true
		}
	}
	return out
}
