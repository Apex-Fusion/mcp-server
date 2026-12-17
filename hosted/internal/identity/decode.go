package identity

import (
	"fmt"
	"math/big"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/blinklabs-io/plutigo/data"
)

const (
	maxSafeInt   = 1<<53 - 1 // The TS builder accepts the same integer range.
	maxRecordInt = 1<<63 - 1
)

var (
	keyTypes    = [...]string{"Ed25519", "P256"}
	partyRoles  = [...]string{"Accountable", "Responsible", "Provider", "Distributor", "Guardian"}
	signerTypes = [...]string{"KeyHash", "Script", "ControllerSet"}
	statusTypes = [...]string{"Active", "Suspended", "Revoked", "Retired"}
	legacyLimit = new(big.Int).Lsh(big.NewInt(1), 64)
)

// Decode reads the shape of a current identity registry datum, live or terminal.
// It does not apply the content rules in Problems.
func Decode(raw []byte) (Record, error) {
	d, err := p.Decode(raw)
	if err != nil {
		return Record{}, fmt.Errorf("decodeIdentityDatum: cbor: not Plutus Data")
	}
	return decodeRecord(d)
}

func decodeRecord(d p.Data) (Record, error) {
	var reader datumReader
	r := reader.record(d)
	if reader.err != nil {
		return Record{}, fmt.Errorf("decodeIdentityDatum: %w", reader.err)
	}
	return r, nil
}

// DecodeLegacy reads the old registry layout. The self-declared timestamp is
// checked but is not used for adoption.
func DecodeLegacy(raw []byte) (LegacyRecord, error) {
	d, err := p.Decode(raw)
	if err != nil {
		return LegacyRecord{}, fmt.Errorf("decodeLegacyDatum: cbor: not Plutus Data")
	}
	var reader datumReader
	r := reader.legacy(d)
	if reader.err != nil {
		return LegacyRecord{}, fmt.Errorf("decodeLegacyDatum: %w", reader.err)
	}
	return r, nil
}

// datumReader records the first shape error so fields can be read in wire order.
type datumReader struct{ err error }

func (r *datumReader) fail(path, problem string, args ...any) {
	if r.err == nil {
		if len(args) != 0 {
			problem = fmt.Sprintf(problem, args...)
		}
		r.err = fmt.Errorf("%s: %s", path, problem)
	}
}

func (r *datumReader) tag(d p.Data, path string) (uint, []p.Data, bool) {
	if r.err != nil {
		return 0, nil, false
	}
	i, fields, err := p.Tag(d)
	if err != nil {
		r.fail(path, "expected a constructor")
		return 0, nil, false
	}
	return i, fields, true
}

func (r *datumReader) fields(d p.Data, path string, index uint, count int) []p.Data {
	i, fields, ok := r.tag(d, path)
	if !ok {
		return nil
	}
	if i != index {
		r.fail(path, "expected constructor %d, got %d", index, i)
		return nil
	}
	if len(fields) != count {
		r.fail(path, "expected %d fields, got %d", count, len(fields))
		return nil
	}
	return fields
}

func (r *datumReader) variant(d p.Data, path string, arities ...int) (uint, []p.Data) {
	i, fields, ok := r.tag(d, path)
	if !ok {
		return 0, nil
	}
	if i >= uint(len(arities)) {
		r.fail(path, "unknown constructor %d (expected 0..%d)", i, len(arities)-1)
		return 0, nil
	}
	if len(fields) != arities[i] {
		r.fail(path, "expected %d fields, got %d", arities[i], len(fields))
		return 0, nil
	}
	return i, fields
}

func (r *datumReader) bytes(d p.Data, path string, size int) string {
	if r.err != nil {
		return ""
	}
	v, err := p.Hex(d, size)
	if err != nil {
		r.err = fmt.Errorf("%s: %w", path, err)
	}
	return v
}

func (r *datumReader) bytesAny(d p.Data, path string) string { return r.bytes(d, path, -1) }
func (r *datumReader) id(d p.Data, path string) string       { return r.bytes(d, path, 32) }

func (r *datumReader) integer(d p.Data, path string) *big.Int {
	if r.err != nil {
		return nil
	}
	v, ok := d.(*data.Integer)
	if !ok || v.Inner == nil {
		r.fail(path, "expected an integer")
		return nil
	}
	return v.Inner
}

func (r *datumReader) number(d p.Data, path string, limit int64) int64 {
	v := r.integer(d, path)
	if v == nil {
		return 0
	}
	if !v.IsInt64() || v.Sign() < 0 || v.Int64() > limit {
		r.fail(path, "integer %s outside [0, %d]", v, limit)
		return 0
	}
	n := v.Int64()
	if n > maxSafeInt {
		r.fail(path, "integer outside the safe range of this tool")
		return 0
	}
	return n
}

func (r *datumReader) int(d p.Data, path string) int64  { return r.number(d, path, maxRecordInt) }
func (r *datumReader) time(d p.Data, path string) int64 { return r.number(d, path, MaxTimeMS) }

func itemPath(path string, i int) string { return fmt.Sprintf("%s[%d]", path, i) }

func readList[T any](r *datumReader, d p.Data, path string, read func(p.Data, string) T) []T {
	if r.err != nil {
		return nil
	}
	items, err := p.Items(d)
	if err != nil {
		r.err = fmt.Errorf("%s: %w", path, err)
		return nil
	}
	out := make([]T, len(items))
	for i, item := range items {
		out[i] = read(item, itemPath(path, i))
		if r.err != nil {
			return nil
		}
	}
	return out
}

func (r *datumReader) some(d p.Data, path string) p.Data {
	i, f := r.variant(d, path, 1, 0)
	if r.err != nil || i == 1 {
		return nil
	}
	return f[0]
}

func readOption[T any](r *datumReader, d p.Data, path string, read func(p.Data, string) T) *T {
	if v := r.some(d, path); v != nil {
		return new(read(v, path))
	}
	return nil
}

func (r *datumReader) optionalID(d p.Data, path string) string {
	if v := r.some(d, path); v != nil {
		return r.id(v, path)
	}
	return ""
}

func (r *datumReader) signer(d p.Data, path string) Signer {
	i, f := r.variant(d, path, 1, 1, 0)
	if r.err != nil {
		return Signer{}
	}
	s := Signer{Type: signerTypes[i]}
	if i != 2 {
		s.Hash = r.bytes(f[0], path+".hash", 28)
	}
	return s
}

func (r *datumReader) key(d p.Data, path string) Key {
	f := r.fields(d, path, 0, 4)
	if f == nil {
		return Key{}
	}
	i, _ := r.variant(f[0], path+".key_type", 0, 0)
	return Key{
		KeyType: keyTypes[i], Key: r.bytesAny(f[1], path+".key"),
		Purposes: r.int(f[2], path+".purposes"), Pop: readOption(r, f[3], path+".pop", r.bytesAny),
	}
}

func (r *datumReader) party(d p.Data, path string) Party {
	f := r.fields(d, path, 0, 7)
	if f == nil {
		return Party{}
	}
	i, _ := r.variant(f[0], path+".role", 0, 0, 0, 0, 0)
	return Party{
		Role: partyRoles[i], Signer: r.signer(f[1], path+".signer"),
		Organisation: readOption(r, f[2], path+".organisation", r.bytesAny),
		NotBefore:    r.time(f[3], path+".not_before"), NotAfter: readOption(r, f[4], path+".not_after", r.time),
		Rights: r.int(f[5], path+".rights"), RemovalAfter: readOption(r, f[6], path+".removal_after", r.time),
	}
}

func (r *datumReader) recovery(d p.Data, path string) PendingRecovery {
	f := r.fields(d, path, 0, 2)
	if f == nil {
		return PendingRecovery{}
	}
	return PendingRecovery{NewController: r.id(f[0], path+".new_controller"), EffectiveAfter: r.time(f[1], path+".effective_after")}
}

func (r *datumReader) lineage(d p.Data, path string) Lineage {
	i, f := r.variant(d, path, 0, 3)
	if r.err != nil {
		return Lineage{}
	}
	if i == 0 {
		return Lineage{Type: "Root"}
	}
	return Lineage{Type: "Subagent", Parent: r.id(f[0], path+".parent"), ParentEpoch: r.int(f[1], path+".parent_epoch"), Depth: r.int(f[2], path+".depth")}
}

func (r *datumReader) hold(d p.Data, path string) Hold {
	f := r.fields(d, path, 0, 4)
	if f == nil {
		return Hold{}
	}
	return Hold{
		By: r.signer(f[0], path+".by"), Reason: r.int(f[1], path+".reason"),
		Since: r.time(f[2], path+".since"), Until: r.time(f[3], path+".until"),
	}
}

func (r *datumReader) status(d p.Data, path string) Status {
	i, f := r.variant(d, path, 0, 1, 5, 2)
	if r.err != nil {
		return Status{}
	}
	s := Status{Type: statusTypes[i]}
	switch i {
	case 1:
		s.Holds = readList(r, f[0], path+".holds", r.hold)
	case 2:
		s.By = r.signer(f[0], path+".by")
		s.Reason = r.int(f[1], path+".reason")
		s.At = r.time(f[2], path+".at")
		s.InvalidFrom = readOption(r, f[3], path+".invalid_from", r.time)
		s.Successor = r.optionalID(f[4], path+".successor")
	case 3:
		s.At = r.time(f[0], path+".at")
		s.Successor = r.optionalID(f[1], path+".successor")
	}
	return s
}

func (r *datumReader) record(d p.Data) Record {
	f := r.fields(d, "record", 0, 14)
	if f == nil {
		return Record{}
	}
	return Record{
		Controller: r.id(f[0], "record.controller"), Keys: readList(r, f[1], "record.keys", r.key),
		Parties: readList(r, f[2], "record.parties", r.party), GuardianThreshold: r.int(f[3], "record.guardian_threshold"),
		PendingRecovery: readOption(r, f[4], "record.pending_recovery", r.recovery), Lineage: r.lineage(f[5], "record.lineage"),
		SubagentEpoch: r.int(f[6], "record.subagent_epoch"), Name: r.bytesAny(f[7], "record.name"),
		Description: r.bytesAny(f[8], "record.description"), Framework: r.bytesAny(f[9], "record.framework"),
		Endpoint: r.bytesAny(f[10], "record.endpoint"), Capabilities: readList(r, f[11], "record.capabilities", r.bytesAny),
		CreatedAt: r.time(f[12], "record.created_at"), Status: r.status(f[13], "record.status"),
	}
}

func (r *datumReader) legacy(d p.Data) LegacyRecord {
	f := r.fields(d, "legacy", 0, 7)
	if f == nil {
		return LegacyRecord{}
	}
	ownerType, owner := r.variant(f[0], "legacy.owner", 1, 1)
	if r.err != nil {
		return LegacyRecord{}
	}
	out := LegacyRecord{
		Owner: Signer{Type: [...]string{"VerificationKey", "Script"}[ownerType], Hash: r.bytes(owner[0], "legacy.owner.hash", 28)},
		Name:  r.bytesAny(f[1], "legacy.name"), Description: r.bytesAny(f[2], "legacy.description"),
		Capabilities: readList(r, f[3], "legacy.capabilities", r.bytesAny),
		Framework:    r.bytesAny(f[4], "legacy.framework"), Endpoint: r.bytesAny(f[5], "legacy.endpoint"),
	}
	if t := r.integer(f[6], "legacy.registered_at"); t != nil && t.CmpAbs(legacyLimit) > 0 {
		r.fail("legacy.registered_at", "integer %s outside [-%s, %s]", t, legacyLimit, legacyLimit)
	}
	return out
}
