// Package attestation builds and reads Vector attestations without signing them.
package attestation

import (
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	maxTime = identity.MaxTimeMS
	maxSafe = 1<<53 - 1
)

type anchor struct{ URI, SHA256 string }

type link struct {
	Rel    int64
	Target string
}

type revocation struct {
	At     int64
	Reason *big.Int
}

// Byte fields are hex. Locator needs a pointer: Some(empty) is not None.
// A nil Revoked is AttActive. A read retains the exact revocation reason.
type datum struct {
	Subject, Issuer, IssuerID, Profile, Digest, EnvelopeSig string
	Type, IssuedAt                                          int64
	Locator                                                 *string
	Format, ValidFrom, ValidUntil                           *int64
	Solicited                                               bool
	Revoked                                                 *revocation
	Contested                                               *anchor
	Links                                                   []link
}

func decodeDatum(raw []byte, readWide bool) (datum, error) {
	x, err := p.Decode(raw)
	if err != nil {
		return datum{}, errors.New("decodeAttestationDatum: cbor: not Plutus Data")
	}
	return datumFromData(x, readWide)
}

func datumFromData(x p.Data, readWide bool) (datum, error) {
	const at = "attestation"
	var r dataReader
	f := r.fields(x, at, 0, 16)
	if r.err != nil {
		return datum{}, r.err
	}
	var revoked *revocation
	if r.variant(f[13], at+".status") == 0 {
		r.fields(f[13], at+".status", 0, 0)
	} else if status := r.fields(f[13], at+".status", 1, 2); status != nil {
		revoked = &revocation{
			At:     r.number(status[0], at+".status.at", maxTime),
			Reason: r.integer(status[1], at+".status.reason"),
		}
		if !readWide {
			r.bounded(revoked.Reason, at+".status.reason", math.MaxInt64)
		}
	}
	a := datum{
		Subject: r.bytes(f[0], at+".subject", 32), Issuer: r.bytes(f[1], at+".issuer", 32),
		IssuerID: r.optionalFixedBytes(f[2], at+".issuer_id", 32), Type: r.number(f[3], at+".att_type", math.MaxInt64),
		Format: r.optionalNumber(f[4], at+".format", math.MaxInt64), Profile: r.optionalFixedBytes(f[5], at+".profile", 32),
		Digest:  r.bytes(f[6], at+".digest", 32),
		Revoked: revoked,
	}
	if inner := r.optional(f[7], at+".locator"); inner != nil {
		a.Locator = new(r.bytes(inner, at+".locator", -1))
	}
	a.EnvelopeSig = r.optionalFixedBytes(f[8], at+".envelope_sig", 64)
	a.IssuedAt = r.number(f[9], at+".issued_at", maxTime)
	a.ValidFrom = r.optionalNumber(f[10], at+".valid_from", maxTime)
	a.ValidUntil = r.optionalNumber(f[11], at+".valid_until", maxTime)
	flag := r.variant(f[12], at+".solicited")
	r.fields(f[12], at+".solicited", flag, 0)
	a.Solicited = flag == 1
	if inner := r.optional(f[14], at+".contested"); inner != nil {
		if fs := r.fields(inner, at+".contested", 0, 2); fs != nil {
			a.Contested = &anchor{r.bytes(fs[0], at+".contested.uri", -1), r.bytes(fs[1], at+".contested.sha256", 32)}
		}
	}
	if r.err == nil {
		items, err := p.Items(f[15])
		r.fail(at+".links", err)
		a.Links = make([]link, len(items))
		for i, item := range items {
			path := fmt.Sprintf("%s.links[%d]", at, i)
			fs := r.fields(item, path, 0, 2)
			if fs == nil {
				break
			}
			a.Links[i] = link{r.number(fs[0], path+".rel", math.MaxInt64), r.bytes(fs[1], path+".target", 32)}
		}
	}
	if r.err != nil {
		return datum{}, r.err
	}
	return a, nil
}

// dataReader keeps the first shape error and names the offending datum field.
type dataReader struct{ err error }

func (r *dataReader) fail(path string, err error) {
	if r.err == nil && err != nil {
		r.err = fmt.Errorf("decodeAttestationDatum: %s: %w", path, err)
	}
}

func (r *dataReader) fields(x p.Data, path string, index uint, count int) []p.Data {
	if r.err != nil {
		return nil
	}
	tag, fields, err := p.Tag(x)
	switch {
	case err != nil:
	case tag != index:
		err = fmt.Errorf("expected constructor %d, got %d", index, tag)
	case len(fields) != count:
		err = fmt.Errorf("expected %d fields, got %d", count, len(fields))
	}
	r.fail(path, err)
	if err != nil {
		return nil
	}
	return fields
}

func (r *dataReader) variant(x p.Data, path string) uint {
	if r.err != nil {
		return 0
	}
	index, _, err := p.Tag(x)
	if err == nil && index > 1 {
		err = fmt.Errorf("unknown constructor %d (expected 0..1)", index)
	}
	r.fail(path, err)
	return index
}

func (r *dataReader) optional(x p.Data, path string) p.Data {
	if r.variant(x, path) == 1 {
		r.fields(x, path, 1, 0)
		return nil
	}
	if fields := r.fields(x, path, 0, 1); fields != nil {
		return fields[0]
	}
	return nil
}

func (r *dataReader) bytes(x p.Data, path string, size int) string {
	if r.err != nil {
		return ""
	}
	h, err := p.Hex(x, size)
	r.fail(path, err)
	return h
}

func (r *dataReader) optionalFixedBytes(x p.Data, path string, size int) string {
	if inner := r.optional(x, path); inner != nil {
		return r.bytes(inner, path, size)
	}
	return ""
}

func (r *dataReader) integer(x p.Data, path string) *big.Int {
	if r.err != nil {
		return nil
	}
	n, ok := x.(*data.Integer)
	if !ok {
		r.fail(path, errors.New("expected an integer"))
		return nil
	}
	return n.Inner
}

func (r *dataReader) bounded(n *big.Int, path string, upper int64) int64 {
	if r.err != nil {
		return 0
	}
	if n.Sign() < 0 || !n.IsInt64() || n.Int64() > upper {
		r.fail(path, fmt.Errorf("integer %s outside [0, %d]", n, upper))
		return 0
	}
	if n.Int64() > maxSafe {
		r.fail(path, errors.New("integer outside the safe range of this tool"))
		return 0
	}
	return n.Int64()
}

func (r *dataReader) number(x p.Data, path string, upper int64) int64 {
	return r.bounded(r.integer(x, path), path, upper)
}

func (r *dataReader) optionalNumber(x p.Data, path string, upper int64) *int64 {
	if inner := r.optional(x, path); inner != nil {
		return new(r.number(inner, path, upper))
	}
	return nil
}

// datumData is used only after schema and content checks, or after decoding
// existing ledger data. Keep all fields that the spend does not change.
func datumData(a datum) p.Data {
	status := p.Constr(0)
	if a.Revoked != nil {
		status = p.Constr(1, p.Int(a.Revoked.At), &data.Integer{Inner: a.Revoked.Reason})
	}
	var reply p.Data
	if a.Contested != nil {
		reply = p.Constr(0, p.Bytes(a.Contested.URI), p.Bytes(a.Contested.SHA256))
	}
	var locator p.Data
	if a.Locator != nil {
		locator = p.Bytes(*a.Locator)
	}
	links := make([]p.Data, len(a.Links))
	for i, l := range a.Links {
		links[i] = p.Constr(0, p.Int(l.Rel), p.Bytes(l.Target))
	}
	return p.Constr(0,
		p.Bytes(a.Subject), p.Bytes(a.Issuer), optFixedBytes(a.IssuerID), p.Int(a.Type), optInt(a.Format), optFixedBytes(a.Profile),
		p.Bytes(a.Digest), p.Option(locator), optFixedBytes(a.EnvelopeSig), p.Int(a.IssuedAt), optInt(a.ValidFrom), optInt(a.ValidUntil),
		p.Bool(a.Solicited), status, p.Option(reply), p.List(links...),
	)
}

func optFixedBytes(s string) p.Data {
	if s == "" {
		return p.Option(nil)
	}
	return p.Option(p.Bytes(s))
}

func optInt(v *int64) p.Data {
	if v == nil {
		return p.Option(nil)
	}
	return p.Option(p.Int(*v))
}

func ledgerData(x p.Data) (common.Datum, error) {
	raw, err := p.Encode(x)
	if err != nil {
		return common.Datum{}, err
	}
	d := common.Datum{Data: x}
	d.SetCbor(raw)
	return d, nil
}

func attestRedeemer(seed string) (common.Datum, error) {
	ref, err := p.OutRef(seed)
	if err != nil {
		return common.Datum{}, err
	}
	return ledgerData(p.Constr(0, ref))
}

func revokeRedeemer(reason int64) (common.Datum, error) {
	return ledgerData(p.Constr(0, p.Int(reason)))
}

func contestRedeemer() (common.Datum, error)  { return ledgerData(p.Constr(1)) }
func withdrawRedeemer() (common.Datum, error) { return ledgerData(p.Constr(2)) }
func burnRedeemer() (common.Datum, error)     { return ledgerData(p.Constr(1)) }
