package attestation

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
)

const (
	dayMS      = 86_400_000
	days90     = 90 * dayMS
	maxRange   = 3_600_000
	minDeposit = 5_000_000
	maxURI     = 256
	maxLinks   = 4
	maxFormat  = 65_535
)

var typeNames = [16]string{0: "identity", 1: "provenance", 2: "software", 3: "environment", 4: "principal_binding", 5: "approval", 15: "other"}
var relationNames = [...]string{"supersedes", "depends_on", "corroborates", "disputes"}

func typeCode(name string) int64 { return int64(slices.Index(typeNames[:], name)) }

func typeName(code int64) string {
	if code >= 0 && code < int64(len(typeNames)) && typeNames[code] != "" {
		return typeNames[code]
	}
	return fmt.Sprintf("reserved type %d", code)
}

func relationName(code int64) string {
	if code >= 0 && code < int64(len(relationNames)) {
		return relationNames[code]
	}
	return fmt.Sprintf("unknown relation %d", code)
}

func validTime(t int64) bool { return t >= 0 && t <= maxTime }

// iso also handles check times and calculated limits outside the datum time range.
func iso(ms int64) string {
	if ms > 8_640_000_000_000_000 || ms < -8_640_000_000_000_000 {
		return strconv.FormatInt(ms, 10)
	}
	t := time.UnixMilli(ms).UTC()
	if year := t.Year(); year < 0 || year > 9999 {
		return fmt.Sprintf("%+07d%s", year, t.Format("-01-02T15:04:05.000Z"))
	}
	return t.Format("2006-01-02T15:04:05.000Z")
}

func isoOr(t *int64, absent string) string {
	if t == nil {
		return absent
	}
	return iso(*t)
}

func attestationProblems(a datum) []string {
	var problems []string
	say := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	say(len(a.Subject) == 64, "the subject must be a 32-byte identifier")
	say(len(a.Issuer) == 64, "the issuer must be a 32-byte Ed25519 public key")
	say(a.IssuerID == "" || len(a.IssuerID) == 64, "issuer_id must be a 32-byte identifier")
	if !(a.Type >= 0 && a.Type <= 5 || a.Type == 15) {
		problems = append(problems, fmt.Sprintf("att_type %d is reserved: use 0 identity, 1 provenance, 2 software, 3 environment, 4 principal binding, 5 approval or 15 other", a.Type))
	}
	if a.Format != nil && (*a.Format < 0 || *a.Format > maxFormat) {
		problems = append(problems, fmt.Sprintf("format must be a CoAP Content-Format number from 0 to %d", maxFormat))
	}
	say(a.Profile == "" || len(a.Profile) == 64, "profile must be 32 bytes (the hash of the profile or type URI)")
	say(len(a.Digest) == 64, "digest must be 32 bytes (the SHA-256 of the document)")
	if a.Locator != nil && len(*a.Locator) > 2*maxURI {
		problems = append(problems, fmt.Sprintf("the locator must be at most %d bytes", maxURI))
	}
	say(a.EnvelopeSig == "" || len(a.EnvelopeSig) == 128, "envelope_sig must be 64 bytes")
	say(validTime(a.IssuedAt), "issued_at is not a valid time")
	if a.ValidUntil == nil {
		if a.Type == 2 || a.Type == 3 {
			problems = append(problems, fmt.Sprintf("type %s needs valid_until (at most 366 days after issued_at)", typeName(a.Type)))
		}
		say(a.ValidFrom == nil || validTime(*a.ValidFrom), "valid_from is not a valid time")
	} else {
		until := *a.ValidUntil
		if a.IssuedAt > until {
			problems = append(problems, fmt.Sprintf("valid_until (%s) must be at or after issued_at (%s, the end of the validity window)", iso(until), iso(a.IssuedAt)))
		}
		if last := a.IssuedAt + 366*dayMS; until > last {
			problems = append(problems, fmt.Sprintf("valid_until (%s) must be at most 366 days after issued_at (%s): at most %s", iso(until), iso(a.IssuedAt), iso(last)))
		}
		say(validTime(until), "valid_until is not a valid time")
		if a.ValidFrom != nil && (!validTime(*a.ValidFrom) || *a.ValidFrom > until) {
			problems = append(problems, fmt.Sprintf("valid_from must be a valid time at or before valid_until (%s)", iso(until)))
		}
	}
	if len(a.Links) > maxLinks {
		problems = append(problems, fmt.Sprintf("at most %d links", maxLinks))
	}
	for i, l := range a.Links {
		if l.Rel < 0 || l.Rel > 3 {
			problems = append(problems, fmt.Sprintf("link %d: the relation must be 0 supersedes, 1 depends_on, 2 corroborates or 3 disputes", i+1))
		}
		if len(l.Target) != 64 {
			problems = append(problems, fmt.Sprintf("link %d: the target must be the 32-byte identifier of another attestation", i+1))
		}
	}
	return problems
}

func anchorProblems(a anchor) []string {
	var problems []string
	if n := len(a.URI) / 2; n < 1 || n > maxURI {
		problems = append(problems, fmt.Sprintf("the contest uri must be 1 to %d bytes, got %d", maxURI, n))
	}
	if len(a.SHA256) != 64 {
		problems = append(problems, "the contest sha256 must be 32 bytes (64 hex characters)")
	}
	return problems
}

func refuse(what string, problems []string) error {
	if len(problems) != 0 {
		return fmt.Errorf("The %s breaks the rules of Part 2 Section 4.1: %s.", what, strings.Join(problems, "; "))
	}
	return nil
}

func withdrawableFrom(a datum) *int64 {
	if a.Revoked != nil && (a.ValidUntil == nil || a.Revoked.At <= *a.ValidUntil) {
		return new(a.Revoked.At + days90)
	}
	if a.ValidUntil != nil {
		return new(*a.ValidUntil + days90)
	}
	return nil
}

func stateAt(a datum, at int64) string {
	switch {
	case a.Revoked != nil:
		return "revoked"
	case a.ValidUntil != nil && at > *a.ValidUntil:
		return "expired"
	case a.ValidFrom != nil && at < *a.ValidFrom || at < a.IssuedAt-maxRange:
		return "not_yet_valid"
	default:
		return "active"
	}
}

func attestWindow(now int64, minutes int, issuedAt *int64) (lo, hi int64, err error) {
	if issuedAt == nil {
		return ledger.WindowAt(now, minutes)
	}
	lo, _, err = ledger.WindowAt(now, 1)
	if err != nil {
		return 0, 0, err
	}
	hi = *issuedAt
	switch {
	case hi < -maxSafe || hi > maxSafe || hi%1000 != 0:
		return 0, 0, fmt.Errorf("issued_at must be a whole second in POSIX milliseconds (a multiple of 1000), got %d.", hi)
	case hi <= now:
		return 0, 0, fmt.Errorf("issued_at (%s) has passed. It is the end of the validity window, so it must be in the future: build again without issued_at for a new time, and sign the new Sig_structure.", iso(hi))
	case hi-lo > maxRange:
		return 0, 0, fmt.Errorf("issued_at (%s) is too far ahead: the validity window is at most one hour, so issued_at can be at most %s.", iso(hi), iso(lo+maxRange))
	}
	return lo, hi, nil
}

func depositAmount(ap3x *float64) (int64, error) {
	if ap3x == nil {
		return minDeposit, nil
	}
	if *ap3x < 5 {
		return 0, errors.New("An attestation locks at least 5 AP3X.")
	}
	if *ap3x >= 1e21 {
		return 0, fmt.Errorf("Amount is out of range: %s", strconv.FormatFloat(*ap3x, 'g', -1, 64))
	}
	amount := strconv.FormatFloat(*ap3x, 'f', -1, 64)
	whole, frac, _ := strings.Cut(amount, ".")
	if len(frac) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", amount)
	}
	value, err := strconv.ParseInt(whole+frac+"000000"[:6-len(frac)], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Amount is out of range: %s", amount)
	}
	return value, nil
}
