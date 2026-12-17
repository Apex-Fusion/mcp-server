package delegation

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
)

const (
	principalKey = "PrincipalKey"
	agent        = "Agent"
	maxTimeMS    = identity.MaxTimeMS
	maxSafeInt   = 1<<53 - 1
)

type Delegator struct {
	Type, Hash, ID string
	Organisation   *string
}

type ValueLimit struct {
	PerTx, Total, PeriodMS int64
}

type Datum struct {
	Delegator                             Delegator
	Parent, Delegate, DelegateKey         string
	Actions, Resources                    []string
	NotBefore, NotAfter, Depth, Remaining int64
	Purpose                               string
	Value                                 *ValueLimit
}

type Entry struct {
	ID         string
	UTxO       common.Utxo
	Delegation Datum
}

// DelegatorData encodes a principal or agent recognized by the delegation and vault scripts.
// Nil means that a key, identifier, or organisation is not valid hex of the required shape.
func DelegatorData(d Delegator) p.Data {
	switch d.Type {
	case principalKey:
		hash := p.Bytes(d.Hash)
		if len(d.Hash) != 56 || hash == nil {
			return nil
		}
		var organisation p.Data
		if d.Organisation != nil {
			organisation = p.Bytes(*d.Organisation)
			if organisation == nil {
				return nil
			}
		}
		return p.Constr(0, hash, p.Option(organisation))
	case agent:
		id := p.Bytes(d.ID)
		if len(d.ID) == 64 && id != nil {
			return p.Constr(1, id)
		}
	}
	return nil
}

func ParseDelegator(v p.Data) (Delegator, error) {
	return parseDelegator(v, "delegator")
}

func parseDelegator(v p.Data, path string) (Delegator, error) {
	tag, fs, err := p.Tag(v)
	if err != nil {
		return Delegator{}, fmt.Errorf("%s: %w", path, err)
	}
	switch tag {
	case 0:
		if len(fs) != 2 {
			return Delegator{}, fmt.Errorf("%s: expected 2 fields, got %d", path, len(fs))
		}
		hash, err := bytesAt(fs[0], path+".hash", 28)
		if err != nil {
			return Delegator{}, err
		}
		org, err := optionAt(fs[1], path+".organisation")
		if err != nil {
			return Delegator{}, err
		}
		d := Delegator{Type: principalKey, Hash: hash}
		if org != nil {
			s, err := bytesAt(org, path+".organisation", -1)
			if err != nil {
				return Delegator{}, err
			}
			d.Organisation = &s
		}
		return d, nil
	case 1:
		if len(fs) != 1 {
			return Delegator{}, fmt.Errorf("%s: expected 1 fields, got %d", path, len(fs))
		}
		id, err := bytesAt(fs[0], path+".id", 32)
		if err != nil {
			return Delegator{}, err
		}
		return Delegator{Type: agent, ID: id}, nil
	default:
		return Delegator{}, fmt.Errorf("%s: unknown constructor %d (expected 0..1)", path, tag)
	}
}

func bytesAt(v p.Data, path string, size int) (string, error) {
	s, err := p.Hex(v, size)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func optionAt(v p.Data, path string) (p.Data, error) {
	x, err := p.Unwrap(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return x, nil
}

func optionalHash(v p.Data, path string) (string, error) {
	x, err := optionAt(v, path)
	if x == nil || err != nil {
		return "", err
	}
	return bytesAt(x, path, 32)
}

func hexList(v p.Data, path string) ([]string, error) {
	items, err := p.Items(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make([]string, len(items))
	for i, item := range items {
		s, err := p.Hex(item, -1)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", path, i, err)
		}
		out[i] = s
	}
	return out, nil
}

func numberAt(v p.Data, path string, limit int64, safe bool) (int64, error) {
	n, ok := v.(*data.Integer)
	if !ok || n.Inner == nil {
		return 0, fmt.Errorf("%s: expected an integer", path)
	}
	if !n.Inner.IsInt64() || n.Inner.Sign() < 0 || n.Inner.Int64() > limit {
		return 0, fmt.Errorf("%s: integer %s outside [0, %d]", path, n.Inner, limit)
	}
	i := n.Inner.Int64()
	if safe && i > maxSafeInt {
		return 0, fmt.Errorf("%s: integer outside the safe range of this tool", path)
	}
	return i, nil
}

// Decode checks the wire layout and integer ranges. Problems checks the rules for a new delegation.
func Decode(raw []byte) (Datum, error) {
	v, err := p.Decode(raw)
	if err != nil {
		return Datum{}, errors.New("decodeDelegationDatum: cbor: not Plutus Data")
	}
	return decodeData(v)
}

func decodeData(v p.Data) (Datum, error) {
	d, err := parseDatum(v)
	if err != nil {
		return Datum{}, fmt.Errorf("decodeDelegationDatum: %w", err)
	}
	return d, nil
}

func parseDatum(v p.Data) (Datum, error) {
	f, err := p.Fields(v, 0, 12)
	if err != nil {
		return Datum{}, fmt.Errorf("delegation: %w", err)
	}
	var d Datum
	if d.Delegator, err = parseDelegator(f[0], "delegation.delegator"); err != nil {
		return Datum{}, err
	}
	if d.Parent, err = optionalHash(f[1], "delegation.parent"); err != nil {
		return Datum{}, err
	}
	if d.Delegate, err = bytesAt(f[2], "delegation.delegate", 32); err != nil {
		return Datum{}, err
	}
	if d.DelegateKey, err = bytesAt(f[3], "delegation.delegate_key", 28); err != nil {
		return Datum{}, err
	}
	if d.Actions, err = hexList(f[4], "delegation.actions"); err != nil {
		return Datum{}, err
	}
	if d.Resources, err = hexList(f[5], "delegation.resources"); err != nil {
		return Datum{}, err
	}
	if d.NotBefore, err = numberAt(f[6], "delegation.not_before", maxTimeMS, true); err != nil {
		return Datum{}, err
	}
	if d.NotAfter, err = numberAt(f[7], "delegation.not_after", maxTimeMS, true); err != nil {
		return Datum{}, err
	}
	if d.Depth, err = numberAt(f[8], "delegation.depth", math.MaxInt64, true); err != nil {
		return Datum{}, err
	}
	if d.Remaining, err = numberAt(f[9], "delegation.remaining", math.MaxInt64, true); err != nil {
		return Datum{}, err
	}
	if d.Purpose, err = optionalHash(f[10], "delegation.purpose"); err != nil {
		return Datum{}, err
	}
	value, err := optionAt(f[11], "delegation.value")
	if err != nil {
		return Datum{}, err
	}
	if value != nil {
		limit, err := parseValueLimit(value)
		if err != nil {
			return Datum{}, err
		}
		d.Value = &limit
	}
	return d, nil
}

func parseValueLimit(v p.Data) (ValueLimit, error) {
	const path = "delegation.value"
	f, err := p.Fields(v, 0, 3)
	if err != nil {
		return ValueLimit{}, fmt.Errorf("%s: %w", path, err)
	}
	perTx, err := numberAt(f[0], path+".per_tx", math.MaxInt64, false)
	if err != nil {
		return ValueLimit{}, err
	}
	total, err := numberAt(f[1], path+".total", math.MaxInt64, false)
	if err != nil {
		return ValueLimit{}, err
	}
	period, err := numberAt(f[2], path+".period_ms", math.MaxInt64, true)
	if err != nil {
		return ValueLimit{}, err
	}
	return ValueLimit{PerTx: perTx, Total: total, PeriodMS: period}, nil
}

// datumData is used after Problems checks the datum of a proposed mint.
func datumData(d Datum) p.Data {
	optionBytes := func(s string) p.Data {
		if s == "" {
			return p.Option(nil)
		}
		return p.Option(p.Bytes(s))
	}
	listBytes := func(ss []string) p.Data {
		values := make([]p.Data, len(ss))
		for i, s := range ss {
			values[i] = p.Bytes(s)
		}
		return p.List(values...)
	}
	var value p.Data
	if d.Value != nil {
		value = p.Constr(0, p.Int(d.Value.PerTx), p.Int(d.Value.Total), p.Int(d.Value.PeriodMS))
	}
	return p.Constr(0, DelegatorData(d.Delegator), optionBytes(d.Parent), p.Bytes(d.Delegate), p.Bytes(d.DelegateKey),
		listBytes(d.Actions), listBytes(d.Resources), p.Int(d.NotBefore), p.Int(d.NotAfter), p.Int(d.Depth), p.Int(d.Remaining), optionBytes(d.Purpose), p.Option(value))
}

func valueJSON(v *ValueLimit, perTx, total string) any {
	if v == nil {
		return nil
	}
	return map[string]any{perTx: strconv.FormatInt(v.PerTx, 10), total: strconv.FormatInt(v.Total, 10), "period_ms": v.PeriodMS}
}
