package attestation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
)

type line struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Result string `json:"result"`
	Detail string `json:"detail"`
}

const (
	pass          = "pass"
	fail          = "fail"
	notApplicable = "not_applicable"
)

type ruleIndex uint8

const (
	authentic ruleIndex = iota
	active
	timeWindow
	envelope
	issuerNotInvalidated
	issuerKeyListed
)

var rules = [...]struct{ id, label string }{
	{"authentic", "The attestation is authentic: one output at the attestation address holds its token (Section 4.1)"},
	{"active", "The status is AttActive"},
	{"time_window", "The time is inside valid_from and valid_until, and not more than one hour before issued_at"},
	{"envelope", "The envelope signature verifies, if there is one (Section 4.2)"},
	{"issuer_not_invalidated", "The issuer identity and its ancestors have no invalid-from time at or before issued_at"},
	{"issuer_key_listed", "A registered issuer listed the issuer key with the assertion purpose when it issued the attestation"},
}

func rule(i ruleIndex, result, detail string) line {
	return line{rules[i].id, rules[i].label, result, detail}
}

func (f family) issuerRecords(ctx context.Context, id string) ([]identity.Entry, string, error) {
	var records []identity.Entry
	for next := id; next != ""; {
		if len(records) > identity.MaxDepth {
			return nil, "", errors.New("The lineage of the issuer is deeper than 4 levels.")
		}
		r, err := identity.Find(ctx, f.c, f.d, next)
		if err != nil {
			return nil, "", err
		}
		if r == nil {
			return records, next, nil
		}
		records = append(records, *r)
		if r.Record.Lineage.Type != "Subagent" {
			break
		}
		next = r.Record.Lineage.Parent
	}
	return records, "", nil
}

func timeCondition(a datum, at int64) line {
	existed := a.IssuedAt - maxRange
	switch {
	case at < existed:
		return rule(timeWindow, fail, fmt.Sprintf("the time %s is more than one hour before issued_at %s, so the attestation did not exist yet", iso(at), iso(a.IssuedAt)))
	case a.ValidFrom != nil && at < *a.ValidFrom:
		return rule(timeWindow, fail, fmt.Sprintf("the time %s is before valid_from %s", iso(at), iso(*a.ValidFrom)))
	case a.ValidUntil != nil && at > *a.ValidUntil:
		return rule(timeWindow, fail, fmt.Sprintf("the time %s is after valid_until %s", iso(at), iso(*a.ValidUntil)))
	default:
		return rule(timeWindow, pass, fmt.Sprintf("the time %s is inside %s to %s (the bounds are inclusive), and not before %s, one hour before issued_at", iso(at), isoOr(a.ValidFrom, "no start"), isoOr(a.ValidUntil, "no end"), iso(existed)))
	}
}

func invalidationCondition(a datum, records []identity.Entry, missing string) line {
	if missing != "" {
		return rule(issuerNotInvalidated, fail, fmt.Sprintf("the record of %s cannot be read, so its invalid-from time is unknown", did(missing)))
	}
	var earliest *int64
	var id string
	for _, record := range records {
		status := record.Record.Status
		if status.Type == "Revoked" && status.InvalidFrom != nil && (earliest == nil || *status.InvalidFrom < *earliest) {
			earliest, id = status.InvalidFrom, record.ID
		}
	}
	if earliest != nil && *earliest <= a.IssuedAt {
		return rule(issuerNotInvalidated, fail, fmt.Sprintf("%s is revoked with the invalid-from time %s, at or before issued_at %s", did(id), iso(*earliest), iso(a.IssuedAt)))
	}
	scope := did(a.IssuerID)
	if ancestors := len(records) - 1; ancestors > 0 {
		suffix := ""
		if ancestors > 1 {
			suffix = "s"
		}
		scope += fmt.Sprintf(" and its %d ancestor%s", ancestors, suffix)
	}
	if earliest == nil {
		return rule(issuerNotInvalidated, pass, scope+" has no invalid-from time")
	}
	return rule(issuerNotInvalidated, pass, fmt.Sprintf("the earliest invalid-from time of %s is %s, after issued_at %s", scope, iso(*earliest), iso(a.IssuedAt)))
}

func (f family) conditions(ctx context.Context, id string, v *entry, at int64) ([]line, error) {
	var lines [len(rules)]line
	if v == nil {
		lines[authentic] = rule(authentic, fail, fmt.Sprintf("no output at %s holds the token %s: it does not exist, it was withdrawn, or it is not confirmed yet", f.d.AttestationAddress, id))
		for i := active; int(i) < len(rules); i++ {
			lines[i] = rule(i, notApplicable, "no attestation to check")
		}
		return lines[:], nil
	}
	a := v.a
	lines[authentic] = rule(authentic, pass, fmt.Sprintf("output %s holds the token %s", v.ref, v.id))
	if a.Revoked == nil {
		lines[active] = rule(active, pass, "the attestation is not revoked")
	} else {
		lines[active] = rule(active, fail, fmt.Sprintf("the attestation was revoked at %s with reason %s", iso(a.Revoked.At), a.Revoked.Reason))
	}
	lines[timeWindow] = timeCondition(a, at)
	if a.EnvelopeSig == "" {
		lines[envelope] = rule(envelope, notApplicable, "the attestation has no envelope signature")
	} else if message, err := sigStructure(a); err == nil && envelopeVerifies(a, message) {
		lines[envelope] = rule(envelope, pass, "envelope_sig verifies with the issuer key")
	} else {
		lines[envelope] = rule(envelope, fail, "envelope_sig does not verify with the issuer key over the Sig_structure")
	}
	if a.IssuerID == "" {
		lines[issuerNotInvalidated] = rule(issuerNotInvalidated, notApplicable, "the issuer is a key without a record: there is no identity to check")
		lines[issuerKeyListed] = rule(issuerKeyListed, notApplicable, "the issuer is a key without a record")
		return lines[:], nil
	}
	records, missing, err := f.issuerRecords(ctx, a.IssuerID)
	if err != nil {
		return nil, err
	}
	lines[issuerNotInvalidated] = invalidationCondition(a, records, missing)
	detail := "the contract checked it when the attestation was made; a later key removal does not undo an earlier signature, so it is not checked again"
	if len(records) > 0 {
		hash := identity.KeyHash(a.Issuer)
		if !identity.ActiveKey(records[0].Record, hash, identity.PurposeAssertion) {
			detail += " (the record does not list the key " + hash + " now)"
		}
	}
	lines[issuerKeyListed] = rule(issuerKeyListed, pass, detail)
	return lines[:], nil
}

type expectations struct {
	attType         *int64
	subject, digest string
	issuer          *issuerFilter
}

func expectationLines(current *entry, e expectations) []line {
	lines := make([]line, 0, 4)
	var a datum
	if current != nil {
		a = current.a
	}
	add := func(id, label, found string, matches bool) {
		result := fail
		if current == nil {
			found = "no attestation to compare"
		} else if matches {
			result = pass
		}
		lines = append(lines, line{id, label, result, found})
	}
	if e.attType != nil {
		add("type", fmt.Sprintf("The type is %s (%d)", typeName(*e.attType), *e.attType), fmt.Sprintf("the attestation has the type %s (%d)", typeName(a.Type), a.Type), a.Type == *e.attType)
	}
	if e.subject != "" {
		add("subject", "The subject is "+did(e.subject), "the attestation is about "+did(a.Subject), a.Subject == e.subject)
	}
	if e.issuer != nil {
		label := "The issuer key has the key hash " + e.issuer.hash
		switch e.issuer.kind {
		case issuerDID:
			label = "The issuer is " + did(e.issuer.value)
		case issuerIDOrKey:
			label = "The issuer is " + did(e.issuer.value) + ", or the issuer key is " + e.issuer.value
		}
		var found string
		if current != nil {
			hash := identity.KeyHash(a.Issuer)
			if a.IssuerID == "" {
				found = "the issuer key has the key hash " + hash + " and no issuer record"
			} else {
				found = "the issuer is " + did(a.IssuerID) + ", with the key hash " + hash
			}
		}
		add("issuer", label, found, current != nil && e.issuer.matches(a))
	}
	if e.digest != "" {
		digest := strings.ToLower(e.digest)
		add("digest", "The digest is "+digest, "the attestation has the digest "+a.Digest, a.Digest == digest)
	}
	return lines
}

func failures(lines []line) int {
	n := 0
	for _, line := range lines {
		if line.Result == fail {
			n++
		}
	}
	return n
}
