package vault

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	liveKind        = "Live"
	returnedKind    = "Returned"
	lovelacePerAP3X = 1_000_000
)

type datum struct {
	kind        string
	owner       delegation.Delegator
	delegation  string
	spent       *big.Int
	periodStart int64
}

func (v datum) encode() ([]byte, error) {
	o := delegation.DelegatorData(v.owner)
	if v.kind == returnedKind {
		return p.Encode(p.Constr(1, o))
	}
	return p.Encode(p.Constr(0, o, p.Bytes(v.delegation), data.NewInteger(v.spent), p.Int(v.periodStart)))
}

func decodeDatum(raw []byte) (datum, error) {
	x, err := p.Decode(raw)
	if err != nil {
		return datum{}, err
	}
	return datumOf(x)
}

func datumOf(x p.Data) (datum, error) {
	tag, fields, err := p.Tag(x)
	if err != nil || tag > 1 || (tag == 0 && len(fields) != 4) || (tag == 1 && len(fields) != 1) {
		return datum{}, errors.New("vault: expected Live or Returned")
	}
	o, err := delegation.ParseDelegator(fields[0])
	if err != nil {
		return datum{}, fmt.Errorf("vault.owner: %w", err)
	}
	if tag == 1 {
		return datum{kind: returnedKind, owner: o}, nil
	}
	id, err := p.Hex(fields[1], 32)
	if err != nil {
		return datum{}, fmt.Errorf("vault.delegation: %w", err)
	}
	spent, ok := fields[2].(*data.Integer)
	if !ok || spent.Inner == nil {
		return datum{}, errors.New("vault.spent: expected an integer")
	}
	periodStart, err := p.Number(fields[3])
	if err != nil || periodStart < 0 || periodStart > 253_402_300_799_999 {
		return datum{}, errors.New("vault.period_start: integer outside the safe time range")
	}
	return datum{kind: liveKind, owner: o, delegation: id, spent: spent.Inner, periodStart: periodStart}, nil
}

func sameOwner(a, b delegation.Delegator) bool {
	if a.Type != b.Type {
		return false
	}
	if a.Type == "Agent" {
		return a.ID == b.ID
	}
	return a.Hash == b.Hash && (a.Organisation == nil && b.Organisation == nil || a.Organisation != nil && b.Organisation != nil && *a.Organisation == *b.Organisation)
}

func ownerText(o delegation.Delegator) string {
	if o.Type == "Agent" {
		return "agent did:vector:" + o.ID
	}
	text := "principal key " + o.Hash
	if o.Organisation != nil {
		raw, _ := hex.DecodeString(*o.Organisation)
		text += " (organisation " + strings.ToValidUTF8(string(raw), "\ufffd") + ")"
	}
	return text
}

// Match the AP3X decimal given by the caller, not a floating-point product.
func openLovelace(n float64) (int64, error) {
	if math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, errors.New("Amount must be a finite number")
	}
	if n < 0 {
		return 0, fmt.Errorf("Amount must not be negative, got %g", n)
	}
	if n > 0 && n < 1e-6 || n >= 1e21 {
		return 0, fmt.Errorf("Amount is out of range: %s", strings.Replace(strconv.FormatFloat(n, 'g', -1, 64), "e-0", "e-", 1))
	}
	s := strconv.FormatFloat(n, 'f', -1, 64)
	whole, fraction, _ := strings.Cut(s, ".")
	if len(fraction) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", s)
	}
	amount, err := strconv.ParseInt(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Amount is out of range: %s", s)
	}
	return amount, nil
}

func parseRef(ref string) (hash string, index uint32, err error) {
	trimmed := strings.TrimFunc(ref, func(r rune) bool {
		return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
	})
	h, i, ok := strings.Cut(trimmed, "#")
	n, e := strconv.ParseUint(i, 10, 32)
	if !ok || e != nil || !isHex(h, 32) {
		return "", 0, fmt.Errorf("Invalid out ref %q: expected <64-hex txid>#<index>", ref)
	}
	return strings.ToLower(h), uint32(n), nil
}

func isHex(s string, bytes int) bool {
	if len(s) != bytes*2 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func formatRef(hash string, index uint32) string {
	return hash + "#" + strconv.FormatUint(uint64(index), 10)
}

func canonicalRef(ref string) (string, error) {
	h, i, err := parseRef(ref)
	if err != nil {
		return "", err
	}
	return formatRef(h, i), nil
}

func inlinePayment(addr string, raw []byte) (*apollo.Payment, error) {
	a, err := common.NewAddress(addr)
	if err != nil {
		return nil, err
	}
	d, err := ledger.Datum(raw)
	if err != nil {
		return nil, err
	}
	return &apollo.Payment{Receiver: a, Datum: &d, IsInline: true}, nil
}

func spendRedeemer(index uint) common.Datum {
	return common.Datum{Data: p.Constr(index)}
}

func collateral(chain *ledger.Chain) error {
	if err := chain.CheckCollateral(); err != nil {
		return errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	return nil
}

// readRef uses the deployment's exact reference, not the address or an older
// script with the same role. Only local refusals carry the impossible label.
func readRef(ctx context.Context, c *provider.Client, d *deployment.Deployment) (common.Utxo, error) {
	const variable = "VECTOR_IDENTITY_VAULT_REF_UTXO"
	ref := d.VaultRef
	if ref == "" {
		return common.Utxo{}, localRefusal(variable + " is not set: it names the UTxO that holds the vault reference script, a value published with the deployment.")
	}
	rows, err := c.ByRef(ctx, []string{ref})
	if err != nil {
		return common.Utxo{}, err
	}
	label := fmt.Sprintf("The vault reference script %s (%s)", ref, variable)
	if len(rows) != 1 || ledger.Ref(rows[0]) != ref {
		return common.Utxo{}, localRefusal(label + " is not an unspent output on the node.")
	}
	script := rows[0].Output.ScriptRef()
	if script == nil {
		return common.Utxo{}, localRefusal(label + " holds no script.")
	}
	if hash := script.Hash().String(); hash != d.VaultHash {
		return common.Utxo{}, localRefusal(fmt.Sprintf("%s holds script %s, not %s.", label, hash, d.VaultHash))
	}
	return rows[0], nil
}
