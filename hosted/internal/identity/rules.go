package identity

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	MaxTimeMS = 253_402_300_799_999
	MaxDepth  = 4

	PurposeAuthentication = 1
	PurposeAssertion      = 2
	PurposeTransaction    = 8
	PurposeDelegation     = 16

	RightSuspend = 1
	RightRevoke  = 2
	RightRecover = 4

	maxKeys         = 8
	maxParties      = 8
	maxHolds        = 10
	maxCapabilities = 16
	days30MS        = 30 * 86_400_000
)

// KeyHash returns blake2b-224 of an Ed25519 or compressed P-256 public key.
func KeyHash(publicKeyHex string) string {
	var key [33]byte
	if len(publicKeyHex) != 64 && len(publicKeyHex) != 66 {
		return ""
	}
	n, err := hex.Decode(key[:], []byte(publicKeyHex))
	if err != nil {
		return ""
	}
	return common.Blake2b224Hash(key[:n]).String()
}

// KeyHasPurpose accepts transaction and delegation purposes only for Ed25519 keys.
func KeyHasPurpose(k Key, purpose int64) bool {
	switch purpose {
	case PurposeAuthentication, PurposeAssertion:
	case PurposeTransaction, PurposeDelegation:
		if k.KeyType != "Ed25519" {
			return false
		}
	default:
		return false
	}
	return k.Purposes/purpose%2 == 1
}

func ActiveKey(r Record, keyHash string, purpose int64) bool {
	if len(keyHash) != 56 {
		return false
	}
	for _, k := range r.Keys {
		if KeyHasPurpose(k, purpose) && strings.EqualFold(KeyHash(k.Key), keyHash) {
			return true
		}
	}
	return false
}

func HasCapability(r Record, capabilityHex string) bool {
	return slices.Contains(r.Capabilities, strings.ToLower(capabilityHex))
}

func HasRight(rights, right int64) bool {
	return right > 0 && rights/right%2 == 1
}

func Covers(p Party, lo, hi int64) bool {
	return p.NotBefore <= lo && (p.NotAfter == nil || *p.NotAfter >= hi)
}

func Accountable(r Record, lo, hi int64) bool {
	for _, p := range r.Parties {
		if p.Role == "Accountable" && Covers(p, lo, hi) {
			return true
		}
	}
	return false
}

func EligibleGuardian(p Party, lo, hi int64) bool {
	return p.Role == "Guardian" && HasRight(p.Rights, RightRecover) && Covers(p, lo, hi)
}

func GuardianBound(r Record, hi int64) bool {
	var guardians int64
	for _, p := range r.Parties {
		if p.Role == "Guardian" && HasRight(p.Rights, RightRecover) && (p.NotAfter == nil || *p.NotAfter >= hi) {
			guardians++
		}
	}
	return r.GuardianThreshold <= guardians
}

func SameSigner(a, b Signer) bool {
	return a.Type == b.Type && (a.Type == "ControllerSet" || a.Hash == b.Hash)
}

func currentAuthor(s Signer, parties []Party) bool {
	if s.Type != "KeyHash" {
		return true
	}
	for _, p := range parties {
		if SameSigner(p.Signer, s) {
			return true
		}
	}
	return false
}

func HoldsOf(s Status) []Hold {
	if s.Type == "Suspended" {
		return s.Holds
	}
	return nil
}

// KeptHolds keeps unexpired holds by current authors other than author, in input order.
func KeptHolds(holds []Hold, parties []Party, lo int64, author Signer) []Hold {
	var kept []Hold
	for _, h := range holds {
		if h.Until > lo && !SameSigner(h.By, author) && currentAuthor(h.By, parties) {
			kept = append(kept, h)
		}
	}
	return kept
}

func Terminal(s Status) bool {
	return s.Type == "Revoked" || s.Type == "Retired"
}

func Tombstone(r Record, status Status) Record {
	r.Keys, r.Parties, r.Capabilities = []Key{}, []Party{}, []string{}
	r.GuardianThreshold, r.PendingRecovery = 0, nil
	r.Description, r.Framework, r.Endpoint = "", "", ""
	r.Status = status
	return r
}

// Effective returns the status used by the contracts for the whole validity interval.
// A child inherits a non-active status before its own holds or party coverage are checked.
func Effective(r Record, records map[string]Record, lo, hi int64) (string, error) {
	return effective(r, records, lo, hi, MaxDepth)
}

func effective(r Record, records map[string]Record, lo, hi int64, left int) (string, error) {
	if Terminal(r.Status) {
		return r.Status.Type, nil
	}
	if r.Lineage.Type == "Subagent" {
		if left == 0 {
			return "", fmt.Errorf("the lineage is deeper than %d levels", MaxDepth)
		}
		parent, ok := records[r.Lineage.Parent]
		if !ok {
			return "", fmt.Errorf("the record of the parent %s is missing", r.Lineage.Parent)
		}
		if parent.SubagentEpoch > r.Lineage.ParentEpoch {
			return "Revoked", nil
		}
		inherited, err := effective(parent, records, lo, hi, left-1)
		if err != nil || inherited != "Active" {
			return inherited, err
		}
	}
	for _, h := range HoldsOf(r.Status) {
		if h.Until > lo {
			return "Suspended", nil
		}
	}
	if !Accountable(r, lo, hi) {
		return "Suspended", nil
	}
	return "Active", nil
}

func RightsWithinRole(role string, rights int64) bool {
	switch role {
	case "Accountable":
		return rights >= 0 && rights <= 3
	case "Responsible", "Provider":
		return rights == 0 || rights == RightSuspend
	case "Distributor":
		return rights == 0
	case "Guardian":
		return rights == 0 || rights == RightRecover
	default:
		return false
	}
}

func SignerAllowed(role string, signer Signer, m1 string) bool {
	accountableOrResponsible := role == "Accountable" || role == "Responsible"
	switch signer.Type {
	case "KeyHash":
		return len(signer.Hash) == 56
	case "Script":
		return accountableOrResponsible && m1 != "" && signer.Hash == m1
	case "ControllerSet":
		return accountableOrResponsible
	default:
		return false
	}
}

func SignerText(s Signer) string {
	switch s.Type {
	case "ControllerSet":
		return "the controller"
	case "Script":
		return "Module-1 (" + s.Hash + ")"
	default:
		return "key hash " + s.Hash
	}
}

func validTime(t int64) bool { return t >= 0 && t <= MaxTimeMS }

// Problems lists the datum rules a record does not meet, in contract order.
// The codec checks the structure; these rules check sizes, rights and content.
func Problems(r Record, m1 string) []string {
	problems := []string{}
	check := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, problem)
		}
	}
	limit := func(n, max int, name string) {
		if n > max {
			problems = append(problems, fmt.Sprintf("at most %d %s", max, name))
		}
	}
	check(len(r.Controller) == 64, "the controller must be a 32-byte Ed25519 public key")
	limit(len(r.Keys), maxKeys, "keys")
	for i, k := range r.Keys {
		keyProblem := func(ok bool, problem string) {
			if !ok {
				problems = append(problems, fmt.Sprintf("key %d%s", i+1, problem))
			}
		}
		if k.KeyType == "Ed25519" {
			keyProblem(len(k.Key) == 64 && k.Pop == nil, ": an Ed25519 key is 32 bytes without a proof")
			keyProblem(k.Purposes >= 1 && k.Purposes <= 27 && k.Purposes&4 == 0,
				": purposes must be a non-empty sum of authentication, assertion, transaction and delegation")
		} else {
			keyProblem(len(k.Key) == 66 && k.Pop != nil && len(*k.Pop) == 128,
				": a P-256 key is a 33-byte compressed point with a 64-byte proof of possession")
			keyProblem(k.Purposes >= 1 && k.Purposes <= 3, ": a P-256 key may have only the authentication and assertion purposes")
		}
		keyProblem(!slices.ContainsFunc(r.Keys[i+1:], func(other Key) bool { return other.Key == k.Key }), " is listed twice")
	}
	limit(len(r.Parties), maxParties, "parties")
	for i, p := range r.Parties {
		partyProblem := func(ok bool, problem string) {
			if !ok {
				problems = append(problems, fmt.Sprintf("party %d (%s, %s)%s", i+1, p.Role, SignerText(p.Signer), problem))
			}
		}
		partyProblem(RightsWithinRole(p.Role, p.Rights), ": rights above the highest rights of the role")
		if !SignerAllowed(p.Role, p.Signer, m1) {
			if p.Signer.Type == "Script" {
				partyProblem(false, ": Module-1 can be only an Accountable or Responsible Party, with the hash of the configuration record")
			} else {
				partyProblem(false, ": the role does not allow this signer")
			}
		}
		partyProblem(p.Organisation == nil || len(*p.Organisation) >= 2 && len(*p.Organisation) <= 128, ": the organisation must be 1 to 64 bytes")
		partyProblem(validTime(p.NotBefore), ": not_before is not a valid time")
		partyProblem(p.NotAfter == nil || validTime(*p.NotAfter) && *p.NotAfter > p.NotBefore, ": not_after must be after not_before")
		partyProblem(p.RemovalAfter == nil || validTime(*p.RemovalAfter), ": removal_after is not a valid time")
		partyProblem(!slices.ContainsFunc(r.Parties[i+1:], func(other Party) bool {
			return other.Role == p.Role && SameSigner(other.Signer, p.Signer)
		}), " is listed twice with the same role and signer")
	}
	check(r.GuardianThreshold >= 0, "the guardian threshold cannot be negative")
	check(r.PendingRecovery == nil || r.GuardianThreshold >= 1, "a pending recovery needs a guardian threshold of at least 1")
	if r.Lineage.Type == "Subagent" {
		check(r.Lineage.Depth >= 1 && r.Lineage.Depth <= MaxDepth, "a subagent's depth is 1 to 4")
		check(r.Endpoint == "", "a subagent has no endpoint")
	}
	check(len(r.Name) >= 2 && len(r.Name) <= 128, "the name must be 1 to 64 bytes")
	check(len(r.Description) <= 512, "the description must be at most 256 bytes")
	check(len(r.Framework) <= 128, "the framework must be at most 64 bytes")
	check(len(r.Endpoint) <= 512, "the endpoint must be at most 256 bytes")
	limit(len(r.Capabilities), maxCapabilities, "capabilities")
	for i, c := range r.Capabilities {
		badLength, duplicate := len(c) < 2 || len(c) > 128, slices.Contains(r.Capabilities[i+1:], c)
		if badLength || duplicate {
			text, err := hex.DecodeString(c)
			if err == nil && utf8.Valid(text) {
				c = strings.TrimPrefix(string(text), "\ufeff")
			}
			label, _ := json.Marshal(c)
			if badLength {
				problems = append(problems, "capability "+string(label)+" must be 1 to 64 bytes")
			}
			if duplicate {
				problems = append(problems, "capability "+string(label)+" is listed twice")
			}
		}
	}
	check(validTime(r.CreatedAt), "created_at is not a valid time")
	if r.Status.Type == "Suspended" {
		holds := r.Status.Holds
		check(len(holds) >= 1 && len(holds) <= maxHolds, "a suspended record has 1 to 10 holds")
		for i, h := range holds {
			if h.Since >= h.Until || h.Until-h.Since > days30MS {
				problems = append(problems, fmt.Sprintf("hold %d: since < until, at most 30 days", i+1))
			}
			if slices.ContainsFunc(holds[i+1:], func(other Hold) bool { return SameSigner(other.By, h.By) }) {
				problems = append(problems, fmt.Sprintf("hold %d: one hold per author", i+1))
			}
		}
	}
	if Terminal(r.Status) {
		check(len(r.Keys) == 0 && len(r.Parties) == 0 && r.GuardianThreshold == 0 && r.PendingRecovery == nil &&
			r.Description == "" && r.Framework == "" && r.Endpoint == "" && len(r.Capabilities) == 0,
			"a tombstone has no keys, parties, threshold, pending recovery, description, framework, endpoint or capabilities")
	}
	return problems
}
