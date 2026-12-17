package identity

import (
	"fmt"
	"slices"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

// Encode writes the canonical Aiken encoding of an identity registry datum.
func Encode(r Record) ([]byte, error) {
	var w datumWriter
	datum := w.record(r)
	if w.err != nil {
		return nil, fmt.Errorf("encodeIdentityDatum: %w", w.err)
	}
	raw, err := p.Encode(datum)
	if err != nil {
		return nil, fmt.Errorf("encodeIdentityDatum: %w", err)
	}
	return raw, nil
}

// SignerData is the signer constructor for records and redeemers. It returns
// nil for an invalid signer.
func SignerData(s Signer) p.Data {
	var w datumWriter
	d := w.signer(s, "signer")
	if w.err != nil {
		return nil
	}
	return d
}

// PartyData is the party constructor for records and redeemers. It returns
// nil for an invalid party shape.
func PartyData(party Party) p.Data {
	var w datumWriter
	d := w.party(party, "party")
	if w.err != nil {
		return nil
	}
	return d
}

// datumWriter records the first shape error before any CBOR is emitted.
type datumWriter struct{ err error }

func (w *datumWriter) fail(path, problem string) {
	if w.err == nil {
		w.err = fmt.Errorf("%s: %s", path, problem)
	}
}

func (w *datumWriter) bytes(v, path string, size int) p.Data {
	if w.err != nil {
		return nil
	}
	d := p.Bytes(v)
	if d == nil {
		w.fail(path, "expected hex")
		return nil
	}
	if size >= 0 && len(v) != size*2 {
		w.err = fmt.Errorf("%s: expected %d bytes, got %d", path, size, len(v)/2)
		return nil
	}
	return d
}

func (w *datumWriter) bytesAny(v, path string) p.Data { return w.bytes(v, path, -1) }
func (w *datumWriter) id(v, path string) p.Data       { return w.bytes(v, path, 32) }

func (w *datumWriter) int(v int64, path string) p.Data {
	if w.err != nil {
		return nil
	}
	if v < -maxSafeInt || v > maxSafeInt {
		w.fail(path, "expected a whole number")
		return nil
	}
	return p.Int(v)
}

func writeList[T any](w *datumWriter, values []T, path string, write func(T, string) p.Data) p.Data {
	if w.err != nil {
		return nil
	}
	items := make([]p.Data, len(values))
	for i, v := range values {
		items[i] = write(v, itemPath(path, i))
		if w.err != nil {
			return nil
		}
	}
	return p.List(items...)
}

func writeOption[T any](v *T, path string, write func(T, string) p.Data) p.Data {
	if v == nil {
		return p.Option(nil)
	}
	return p.Option(write(*v, path))
}

func (w *datumWriter) optionalID(id, path string) p.Data {
	if id == "" {
		return p.Option(nil)
	}
	return p.Option(w.id(id, path))
}

func (w *datumWriter) signer(s Signer, path string) p.Data {
	switch s.Type {
	case "KeyHash":
		return p.Constr(0, w.bytes(s.Hash, path+".hash", 28))
	case "Script":
		return p.Constr(1, w.bytes(s.Hash, path+".hash", 28))
	case "ControllerSet":
		return p.Constr(2)
	default:
		w.fail(path, "unknown signer")
		return nil
	}
}

func (w *datumWriter) key(k Key, path string) p.Data {
	i := slices.Index(keyTypes[:], k.KeyType)
	if i < 0 {
		w.fail(path+".key_type", "unknown key type")
		return nil
	}
	return p.Constr(0, p.Constr(uint(i)), w.bytesAny(k.Key, path+".key"), w.int(k.Purposes, path+".purposes"),
		writeOption(k.Pop, path+".pop", w.bytesAny))
}

func (w *datumWriter) party(party Party, path string) p.Data {
	i := slices.Index(partyRoles[:], party.Role)
	if i < 0 {
		w.fail(path+".role", "unknown role")
		return nil
	}
	return p.Constr(0, p.Constr(uint(i)), w.signer(party.Signer, path+".signer"),
		writeOption(party.Organisation, path+".organisation", w.bytesAny),
		w.int(party.NotBefore, path+".not_before"), writeOption(party.NotAfter, path+".not_after", w.int),
		w.int(party.Rights, path+".rights"), writeOption(party.RemovalAfter, path+".removal_after", w.int))
}

func (w *datumWriter) recovery(r PendingRecovery, path string) p.Data {
	return p.Constr(0, w.id(r.NewController, path+".new_controller"), w.int(r.EffectiveAfter, path+".effective_after"))
}

func (w *datumWriter) lineage(l Lineage, path string) p.Data {
	switch l.Type {
	case "Root":
		return p.Constr(0)
	case "Subagent":
		return p.Constr(1, w.id(l.Parent, path+".parent"), w.int(l.ParentEpoch, path+".parent_epoch"), w.int(l.Depth, path+".depth"))
	default:
		w.fail(path, "unknown lineage")
		return nil
	}
}

func (w *datumWriter) hold(h Hold, path string) p.Data {
	return p.Constr(0, w.signer(h.By, path+".by"), w.int(h.Reason, path+".reason"), w.int(h.Since, path+".since"), w.int(h.Until, path+".until"))
}

func (w *datumWriter) status(s Status, path string) p.Data {
	switch s.Type {
	case "Active":
		return p.Constr(0)
	case "Suspended":
		return p.Constr(1, writeList(w, s.Holds, path+".holds", w.hold))
	case "Revoked":
		return p.Constr(2, w.signer(s.By, path+".by"), w.int(s.Reason, path+".reason"), w.int(s.At, path+".at"),
			writeOption(s.InvalidFrom, path+".invalid_from", w.int), w.optionalID(s.Successor, path+".successor"))
	case "Retired":
		return p.Constr(3, w.int(s.At, path+".at"), w.optionalID(s.Successor, path+".successor"))
	default:
		w.fail(path, "unknown status")
		return nil
	}
}

func (w *datumWriter) record(r Record) p.Data {
	return p.Constr(0,
		w.id(r.Controller, "record.controller"), writeList(w, r.Keys, "record.keys", w.key), writeList(w, r.Parties, "record.parties", w.party),
		w.int(r.GuardianThreshold, "record.guardian_threshold"), writeOption(r.PendingRecovery, "record.pending_recovery", w.recovery),
		w.lineage(r.Lineage, "record.lineage"), w.int(r.SubagentEpoch, "record.subagent_epoch"),
		w.bytesAny(r.Name, "record.name"), w.bytesAny(r.Description, "record.description"),
		w.bytesAny(r.Framework, "record.framework"), w.bytesAny(r.Endpoint, "record.endpoint"),
		writeList(w, r.Capabilities, "record.capabilities", w.bytesAny), w.int(r.CreatedAt, "record.created_at"), w.status(r.Status, "record.status"))
}
