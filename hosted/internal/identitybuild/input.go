package identitybuild

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
)

// JSON Schema also accepts decimal or exponent notation for integers.
type whole int64

func (n *whole) UnmarshalJSON(raw []byte) error {
	value, err := strconv.ParseFloat(string(raw), 64)
	const maxSafe = 1<<53 - 1
	if err != nil || value != math.Trunc(value) || value < -maxSafe || value > maxSafe {
		return errors.New("expected a whole number")
	}
	*n = whole(value)
	return nil
}

// nullable distinguishes an omitted field (keep it) from null (clear it).
type nullable[T any] struct {
	set   bool
	value *T
}

func (n *nullable[T]) UnmarshalJSON(raw []byte) error {
	n.set = true
	return json.Unmarshal(raw, &n.value)
}

type buildInput struct {
	ChangeAddress string `json:"changeAddress"`
	ValidMinutes  whole  `json:"valid_minutes"`
}

type recordInput struct {
	buildInput
	DID string `json:"did"`
}

type profileInput struct {
	Name         *string   `json:"name"`
	Description  *string   `json:"description"`
	Framework    *string   `json:"framework"`
	Endpoint     *string   `json:"endpoint"`
	Capabilities *[]string `json:"capabilities"`
}

type newInput struct {
	buildInput
	profileInput
	Controller        string       `json:"controller"`
	Keys              []keyInput   `json:"keys"`
	Parties           []partyInput `json:"parties"`
	GuardianThreshold whole        `json:"guardian_threshold"`
	Deposit           *float64     `json:"deposit"`
}

type keyInput struct {
	Type     string   `json:"type"`
	Key      string   `json:"key"`
	Purposes []string `json:"purposes"`
	Pop      *string  `json:"pop"`
}

type partyRefInput struct {
	Role   string `json:"role"`
	Signer string `json:"signer"`
}

type partyInput struct {
	partyRefInput
	Organisation *string   `json:"organisation"`
	NotBefore    *whole    `json:"not_before"`
	NotAfter     *whole    `json:"not_after"`
	Rights       *[]string `json:"rights"`
}

type partyRef struct {
	role   string
	signer identity.Signer
}

func (r partyRef) matches(p identity.Party) bool {
	return p.Role == r.role && identity.SameSigner(p.Signer, r.signer)
}

func (r partyRef) text() string { return r.role + " Party (" + identity.SignerText(r.signer) + ")" }

func partyText(p identity.Party) string { return (partyRef{p.Role, p.Signer}).text() }

func partyReference(input partyRefInput, m1 string) (partyRef, error) {
	signer, err := signerFrom(input.Signer, m1)
	return partyRef{input.Role, signer}, err
}

type partySpec struct {
	party     identity.Party
	notBefore *int64
}

func (s partySpec) at(lo int64) identity.Party {
	party := s.party
	party.NotBefore = lo
	if s.notBefore != nil {
		party.NotBefore = *s.notBefore
	}
	return party
}

func partiesFrom(inputs []partyInput, m1 string) ([]partySpec, error) {
	parties := make([]partySpec, 0, len(inputs))
	for _, in := range inputs {
		ref, err := partyReference(in.partyRefInput, m1)
		if err != nil {
			return nil, err
		}
		rights := maxRights[ref.role]
		if in.Rights != nil {
			rights = mask(*in.Rights, rightBits)
		}
		parties = append(parties, partySpec{
			party:     identity.Party{Role: ref.role, Signer: ref.signer, Organisation: mapText(in.Organisation, textHex), NotAfter: (*int64)(in.NotAfter), Rights: rights},
			notBefore: (*int64)(in.NotBefore),
		})
	}
	return parties, nil
}

const (
	suspendRight = 1
	revokeRight  = 2
	recoverRight = 4
)

var (
	maxRights        = map[string]int64{"Accountable": 3, "Responsible": 1, "Provider": 1, "Distributor": 0, "Guardian": 4}
	rightBits        = map[string]int64{"suspend": suspendRight, "revoke": revokeRight, "recover": recoverRight}
	purposeBits      = map[string]int64{"authentication": 1, "assertion": 2, "transaction": 8, "delegation": 16}
	controllerSet    = identity.Signer{Type: "ControllerSet"}
	keyHashPattern   = regexp.MustCompile(`^[a-f0-9]{56}$`)
	legacyDIDPattern = regexp.MustCompile(`^did:vector:agent:([a-f0-9]{56}):[a-f0-9]{64}$`)
)

func mask(names []string, values map[string]int64) (bits int64) {
	for _, name := range names {
		bits |= values[name]
	}
	return bits
}

func presentNames(bits int64, values map[string]int64, order ...string) []string {
	var names []string
	for _, name := range order {
		if identity.HasRight(bits, values[name]) {
			names = append(names, name)
		}
	}
	return names
}

func rightsText(rights int64) string {
	return orText(strings.Join(presentNames(rights, rightBits, "suspend", "revoke", "recover"), " and "), "no rights")
}

func keysFrom(inputs []keyInput) []identity.Key {
	keys := make([]identity.Key, 0, len(inputs))
	for _, k := range inputs {
		keys = append(keys, identity.Key{
			KeyType: orText(k.Type, "Ed25519"), Key: strings.ToLower(k.Key),
			Purposes: mask(k.Purposes, purposeBits), Pop: mapText(k.Pop, strings.ToLower),
		})
	}
	return keys
}

func isModule1Ref(ref string) bool {
	ref = strings.ToLower(strings.TrimSpace(ref))
	return ref == "module1" || ref == "module-1"
}

func signerFrom(ref, m1 string) (identity.Signer, error) {
	value := strings.ToLower(strings.TrimSpace(ref))
	switch value {
	case "controller", "controllerset":
		return controllerSet, nil
	case "module1", "module-1":
		if m1 == "" {
			return identity.Signer{}, errors.New("A party with signer 'module1' needs the configuration record of the identity registry, which does not exist yet (Part 2 Section 3.8).")
		}
		return identity.Signer{Type: "Script", Hash: m1}, nil
	}
	if keyHashPattern.MatchString(value) {
		return identity.Signer{Type: "KeyHash", Hash: value}, nil
	}
	return identity.Signer{}, fmt.Errorf("Signer %s is not 'controller', 'module1' or a 56-hex key hash.", quote(cutUTF16(ref, 80)))
}

func signerRef(s identity.Signer) string {
	switch s.Type {
	case "ControllerSet":
		return "controller"
	case "Script":
		return "module1"
	default:
		return s.Hash
	}
}

func adoptionID(value string) (string, error) {
	if legacy := legacyDIDPattern.FindStringSubmatch(strings.TrimSpace(value)); legacy != nil && legacy[1] != deployment.LegacyRegistryPolicyID {
		return "", fmt.Errorf("The DID names the policy %s, not the legacy registry %s: only records of the legacy registry can adopt.", legacy[1], deployment.LegacyRegistryPolicyID)
	}
	return ledger.Identifier(value)
}

func optionalID(value *string) (string, error) {
	if value == nil {
		return "", nil
	}
	return ledger.Identifier(*value)
}

func depositOf(value *float64) (*int64, error) {
	if value == nil {
		return nil, nil
	}
	amount := *value
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return nil, fmt.Errorf("Amount must be a finite number, got %v", amount)
	}
	if amount < 0 {
		return nil, fmt.Errorf("Amount must not be negative, got %v", amount)
	}
	if amount != 0 && (amount < 1e-6 || amount >= 1e21) {
		return nil, fmt.Errorf("Amount is out of range: %v", amount)
	}
	text := strconv.FormatFloat(amount, 'f', -1, 64)
	integer, fraction, _ := strings.Cut(text, ".")
	if len(fraction) > 6 {
		return nil, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", text)
	}
	lovelace, err := strconv.ParseInt(integer+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("Amount is out of range: %s", text)
	}
	return &lovelace, nil
}

type profileField struct {
	name  string
	input *string
	value *string
}

func (in profileInput) stringsOf(record *identity.Record) [4]profileField {
	return [4]profileField{
		{"name", in.Name, &record.Name}, {"description", in.Description, &record.Description},
		{"framework", in.Framework, &record.Framework}, {"endpoint", in.Endpoint, &record.Endpoint},
	}
}

func (in profileInput) apply(record *identity.Record) {
	for _, f := range in.stringsOf(record) {
		if f.input != nil {
			*f.value = textHex(*f.input)
		}
	}
	if in.Capabilities != nil {
		record.Capabilities = capabilitiesOf(*in.Capabilities)
	}
}

func capabilitiesOf(names []string) []string {
	hexes := make([]string, len(names))
	for i, name := range names {
		hexes[i] = textHex(name)
	}
	return hexes
}

func mapText(value *string, convert func(string) string) *string {
	if value == nil {
		return nil
	}
	converted := convert(*value)
	return &converted
}

func textHex(s string) string { return hex.EncodeToString([]byte(s)) }

func textOf(s, fallback string) string {
	bytes, err := hex.DecodeString(s)
	if err != nil || !utf8.Valid(bytes) {
		return fallback
	}
	return strings.TrimPrefix(string(bytes), "\ufeff")
}

func quote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func cutUTF16(s string, n int) string {
	for i, r := range s {
		n -= utf16.RuneLen(r)
		if n < 0 {
			return s[:i]
		}
	}
	return s
}

func orText(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
