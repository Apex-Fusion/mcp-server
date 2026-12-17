package delegation

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	HireAction        = "marketplace.hire.v1"
	purposeDelegation = identity.PurposeDelegation
	maxActions        = 16
	maxResources      = 8
	maxLimit          = 10_000_000_000
)

func EscrowResource(escrowHash string) string { return "script:" + strings.ToLower(escrowHash) }
func did(id string) string                    { return "did:vector:" + id }

func fixedHex(s string, length int) bool {
	if len(s) != length*2 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return false
		}
	}
	return true
}

func jsonQuote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func isoOrRaw(ms int64) string {
	// Date.toISOString uses six year digits outside [0, 9999] and rejects larger instants.
	if ms >= 0 && ms <= maxTimeMS {
		return render.ISO(ms)
	}
	if ms < -8_640_000_000_000_000 || ms > 8_640_000_000_000_000 {
		return strconv.FormatInt(ms, 10)
	}
	s := render.ISO(ms)
	i := strings.IndexByte(s[1:], '-') + 1
	year, err := strconv.Atoi(s[:i])
	if err != nil || year >= 0 && year < 10_000 {
		return s
	}
	return fmt.Sprintf("%+07d%s", year, s[i:])
}

func externalScheme(s string) int {
	switch {
	case strings.HasPrefix(s, "oauth:"):
		return len("oauth:")
	case strings.HasPrefix(s, "mcp:"):
		return len("mcp:")
	case strings.HasPrefix(s, "https://"):
		return len("https://")
	default:
		return 0
	}
}

func validExternal(s string, start int) bool {
	if start == len(s) {
		return false
	}
	for i := start; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func internalName(s string) bool {
	segment := false
	for i := range len(s) {
		b := s[i]
		switch {
		case b >= 'a' && b <= 'z', b >= '0' && b <= '9', b == '-':
			segment = true
		case b == '.' && segment:
			segment = false
		default:
			return false
		}
	}
	return segment
}

func isAction(s string) bool {
	if scheme := externalScheme(s); scheme != 0 {
		return validExternal(s, scheme)
	}
	return internalName(s)
}

func validActionPattern(s string) bool {
	if s == "*" {
		return true
	}
	if scheme := externalScheme(s); scheme != 0 {
		return validExternal(s, scheme)
	}
	return internalName(strings.TrimSuffix(s, ".*"))
}

func isResource(s string) bool {
	if scheme := externalScheme(s); scheme != 0 {
		return validExternal(s, scheme)
	}
	hash, ok := strings.CutPrefix(s, "script:")
	if !ok || len(hash) != 56 {
		return false
	}
	for i := range len(hash) {
		b := hash[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

// PatternsCover uses whole dotted prefixes for internal names, and exact matches for external names.
// Its inputs are decoded UTF-8 strings, not the hex bytes in a datum.
func PatternsCover(patterns []string, value string) bool {
	for _, s := range patterns {
		if s == "*" || s == value {
			return true
		}
		if len(s) >= 3 && strings.HasSuffix(s, ".*") && externalScheme(s) == 0 && !strings.HasPrefix(s, "script:") && strings.HasPrefix(value, s[:len(s)-1]) {
			return true
		}
	}
	return false
}

func decodedText(h string) (string, bool) {
	b, err := hex.DecodeString(h)
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	return strings.TrimPrefix(string(b), "\ufeff"), true
}

// PatternsOf replaces bytes that are not UTF-8 with an empty pattern.
func PatternsOf(hexes []string) []string {
	patterns := make([]string, len(hexes))
	for i, h := range hexes {
		patterns[i], _ = decodedText(h)
	}
	return patterns
}

func encText(s string) string { return hex.EncodeToString([]byte(s)) }

// Problems checks the delegation rules beyond the CBOR shape.
func Problems(d Datum) []string {
	var problems []string
	say := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	if d.Delegator.Type == principalKey {
		say(fixedHex(d.Delegator.Hash, 28), "the principal key hash must be 28 bytes")
		org := d.Delegator.Organisation
		say(org == nil || len(*org) >= 2 && len(*org) <= 128 && fixedHex(*org, len(*org)/2), "the organisation must be 1 to 64 bytes")
	} else {
		say(d.Delegator.Type == agent && fixedHex(d.Delegator.ID, 32), "the delegator agent must be a 32-byte identifier")
	}
	say(d.Parent == "" || fixedHex(d.Parent, 32), "the parent must be a 32-byte delegation identifier")
	say(fixedHex(d.Delegate, 32), "the delegate must be a 32-byte identifier")
	say(fixedHex(d.DelegateKey, 28), "the delegate key must be a 28-byte key hash")
	if len(d.Actions) < 1 || len(d.Actions) > maxActions {
		problems = append(problems, fmt.Sprintf("1 to %d action patterns, got %d", maxActions, len(d.Actions)))
	}
	for _, h := range d.Actions {
		a, _ := decodedText(h)
		if !validActionPattern(a) {
			problems = append(problems, jsonQuote(a)+` is not an action pattern ("*", a name such as ocr.extract.v1, a prefix such as ocr.*, or oauth:, mcp: or https:// with visible characters after it)`)
		}
	}
	if len(d.Resources) > maxResources {
		problems = append(problems, fmt.Sprintf("at most %d resource patterns, got %d", maxResources, len(d.Resources)))
	}
	for _, h := range d.Resources {
		r, _ := decodedText(h)
		if r != "*" && !isResource(r) {
			problems = append(problems, jsonQuote(r)+` is not a resource pattern ("*", script:<56 lowercase hex>, or oauth:, mcp: or https:// with visible characters after it)`)
		}
	}
	say(d.NotBefore >= 0 && d.NotBefore <= maxTimeMS, "not_before is not a valid time")
	say(d.NotAfter >= 0 && d.NotAfter <= maxTimeMS, "not_after is not a valid time")
	if d.NotBefore >= d.NotAfter {
		problems = append(problems, fmt.Sprintf("not_before (%s) must be before not_after (%s)", isoOrRaw(d.NotBefore), isoOrRaw(d.NotAfter)))
	}
	say(d.Depth >= 1, "the depth must be at least 1")
	say(d.Remaining >= 0, "remaining cannot be negative")
	if d.Depth > maxDepth || d.Remaining > maxDepth || d.Depth+d.Remaining > maxDepth {
		problems = append(problems, fmt.Sprintf("depth %d plus remaining %d must be at most %d", d.Depth, d.Remaining, maxDepth))
	}
	say(d.Purpose == "" || fixedHex(d.Purpose, 32), "the purpose must be 32 bytes (the hash of a purpose text or mandate)")
	if v := d.Value; v != nil {
		say(v.PerTx >= 0, "per_tx cannot be negative")
		if v.PerTx > v.Total {
			problems = append(problems, fmt.Sprintf("per_tx (%d) must be at most total (%d)", v.PerTx, v.Total))
		}
		if v.Total > maxLimit {
			problems = append(problems, fmt.Sprintf("total (%d) must be at most 10,000 AP3X (%d)", v.Total, maxLimit))
		}
		say(v.PeriodMS >= 1 && v.PeriodMS <= maxSafeInt, "period_ms must be a whole number of at least 1")
	}
	return problems
}

func patternText(patterns []string) string {
	if len(patterns) == 0 {
		return "none"
	}
	var b strings.Builder
	for i, pattern := range patterns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(jsonQuote(pattern))
	}
	return b.String()
}

func narrowingProblems(child, parent Datum) []string {
	var problems []string
	outside := func(kind string, uses, grants []string) {
		permitted := PatternsOf(grants)
		var wide []string
		for _, h := range uses {
			text, _ := decodedText(h)
			if !PatternsCover(permitted, text) {
				wide = append(wide, text)
			}
		}
		if len(wide) != 0 {
			problems = append(problems, fmt.Sprintf("no %s pattern of the parent (%s) covers %s", kind, patternText(permitted), patternText(wide)))
		}
	}
	outside("action", child.Actions, parent.Actions)
	outside("resource", child.Resources, parent.Resources)
	if child.NotBefore < parent.NotBefore || child.NotAfter > parent.NotAfter {
		problems = append(problems, fmt.Sprintf("the period (%s to %s) must be inside the parent's (%s to %s)", isoOrRaw(child.NotBefore), isoOrRaw(child.NotAfter), isoOrRaw(parent.NotBefore), isoOrRaw(parent.NotAfter)))
	}
	if child.Depth != parent.Depth+1 {
		problems = append(problems, fmt.Sprintf("the depth must be the parent's plus one (%d)", parent.Depth+1))
	}
	if child.Remaining > parent.Remaining-1 {
		problems = append(problems, fmt.Sprintf("remaining (%d) must be at most the parent's minus one (%d)", child.Remaining, parent.Remaining-1))
	}
	p, c := parent.Value, child.Value
	if p == nil {
		return problems
	}
	if c == nil {
		return append(problems, fmt.Sprintf("the parent has a value limit (per_tx %s, total %s, period_ms %d), so the child needs one within it", render.AP3X(p.PerTx), render.AP3X(p.Total), p.PeriodMS))
	}
	if c.PerTx > p.PerTx {
		problems = append(problems, fmt.Sprintf("per_tx %s must be at most the parent's %s", render.AP3X(c.PerTx), render.AP3X(p.PerTx)))
	}
	if c.Total > p.Total {
		problems = append(problems, fmt.Sprintf("total %s must be at most the parent's %s", render.AP3X(c.Total), render.AP3X(p.Total)))
	}
	if c.PeriodMS < p.PeriodMS {
		problems = append(problems, fmt.Sprintf("period_ms (%d) must be at least the parent's (%d)", c.PeriodMS, p.PeriodMS))
	}
	return problems
}

// UseProblems checks a delegation chain and the current records over the requested validity window.
// It does not check signatures. The chain and records must come from authentic outputs.
func UseProblems(chain []Entry, records map[string]identity.Record, action, resource string, lo, hi int64) []string {
	if len(chain) == 0 {
		return []string{"no delegation is given"}
	}
	problems := make([]string, 0)
	statusOf := func(r identity.Record) string {
		status, err := identity.Effective(r, records, lo, hi)
		if err != nil {
			return fmt.Sprintf("unknown (%s)", err)
		}
		return status
	}
	leaf := chain[0]
	l := leaf.Delegation
	if !PatternsCover(PatternsOf(l.Actions), action) {
		problems = append(problems, fmt.Sprintf("no action pattern of the delegation %s covers %s", leaf.ID, jsonQuote(action)))
	}
	if !PatternsCover(PatternsOf(l.Resources), resource) {
		message := fmt.Sprintf("no resource pattern of the delegation %s covers %s", leaf.ID, jsonQuote(resource))
		if len(l.Resources) == 0 {
			message += " (an empty resource list covers nothing)"
		}
		problems = append(problems, message)
	}
	if l.NotBefore > lo {
		problems = append(problems, fmt.Sprintf("the delegation %s starts at %s, after the start of the validity window", leaf.ID, isoOrRaw(l.NotBefore)))
	}
	if hi > l.NotAfter {
		problems = append(problems, fmt.Sprintf("the delegation %s ends at %s, before the end of the validity window", leaf.ID, isoOrRaw(l.NotAfter)))
	}
	if len(chain) > maxDepth {
		problems = append(problems, fmt.Sprintf("the chain has %d links, more than %d", len(chain), maxDepth))
	}
	for i, link := range chain {
		d := link.Delegation
		if i+1 < len(chain) {
			if parent := chain[i+1].ID; d.Parent != parent {
				problems = append(problems, fmt.Sprintf("%s is not the parent of %s", parent, link.ID))
			}
		} else if d.Parent != "" {
			problems = append(problems, fmt.Sprintf("the parent delegation %s of %s is missing", d.Parent, link.ID))
		}
		delegate, ok := records[d.Delegate]
		if !ok {
			problems = append(problems, fmt.Sprintf("the record of the delegate %s of %s is missing", did(d.Delegate), link.ID))
			continue
		}
		if status := statusOf(delegate); status != "Active" {
			problems = append(problems, fmt.Sprintf("the delegate %s of %s is %s", did(d.Delegate), link.ID, status))
		}
		if !identity.ActiveKey(delegate, d.DelegateKey, purposeDelegation) {
			problems = append(problems, fmt.Sprintf("%s no longer lists the delegate key %s of %s with the delegation purpose", did(d.Delegate), d.DelegateKey, link.ID))
		}
	}
	root := chain[len(chain)-1].Delegation.Delegator
	if root.Type == agent {
		if r, ok := records[root.ID]; !ok {
			problems = append(problems, fmt.Sprintf("the record of the root delegator %s is missing", did(root.ID)))
		} else if status := statusOf(r); status != "Active" {
			problems = append(problems, fmt.Sprintf("the root delegator %s is %s", did(root.ID), status))
		}
	}
	return problems
}
