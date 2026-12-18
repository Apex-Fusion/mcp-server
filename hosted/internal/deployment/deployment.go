// Package deployment derives the Vector identity scripts from the Aiken blueprint and deployment configuration.
package deployment

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
)

const (
	rootEnv      = "VECTOR_IDENTITY_LEGACY_ROOT"
	seedEnv      = "VECTOR_IDENTITY_CONFIG_SEED"
	policyEnv    = "VECTOR_IDENTITY_POLICY_ID"
	allowlistEnv = "VECTOR_IDENTITY_ALLOWLIST_URL"

	// LegacyRegistryPolicyID is the policy of the audited legacy agent registry.
	LegacyRegistryPolicyID = "be1a0a2912da180757ed3cd61b56bb8eab0188c19dc3c0e3912d2c01"
	// ConfigTokenName is the hex asset name of the identity configuration token.
	ConfigTokenName = "6964656e746974792d636f6e666967"
	// NotConfigured is the refusal for a tool that requires the identity deployment.
	NotConfigured = "The identity registry is not configured on this server: set " + rootEnv + " and " + seedEnv + " to the values published with the identity registry deployment (did:vector method specification, Section 4)."
)

var outRefPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}#(0|[1-9][0-9]{0,5})$`)

// Deployment holds the script hashes, mainnet enterprise addresses, and reference UTxOs.
// Each script is the CBOR byte string that the ledger hashes with its Plutus V3 prefix.
// References are canonical txHash#index strings, or empty when not configured.
type Deployment struct {
	LegacyRoot, ConfigSeed, AllowlistURL                string
	ConfigHolderHash, ConfigHolderAddress               string
	ConfigSealHash, ConfigSealAddress                   string
	IdentityHash, IdentityAddress, IdentityRef          string
	AttestationHash, AttestationAddress, AttestationRef string
	DelegationHash, DelegationAddress, DelegationRef    string
	EscrowHash, EscrowAddress, EscrowRef                string
	VaultHash, VaultAddress, VaultRef                   string
	AdvertHash, AdvertAddress, AdvertRef                string
	Module1Ref                                          string

	ConfigHolderScript, ConfigSealScript common.PlutusV3Script
	IdentityScript, AttestationScript    common.PlutusV3Script
	DelegationScript, EscrowScript       common.PlutusV3Script
	VaultScript, AdvertScript            common.PlutusV3Script
}

// Load reads and derives the deployment. If no identity variable is set, it returns nil.
// Otherwise the root and seed are mandatory, and a policy ID, if set, must match the derived one.
func Load(getenv func(string) string) (*Deployment, error) {
	var present []string
	set := func(name string) string {
		value := strings.TrimFunc(getenv(name), func(r rune) bool {
			// ECMAScript trim includes a BOM and excludes NEXT LINE.
			return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
		})
		if value != "" {
			present = append(present, name)
		}
		return value
	}
	root, seed, policy := set(rootEnv), set(seedEnv), set(policyEnv)
	d := Deployment{AllowlistURL: set(allowlistEnv)}
	refs := [...]struct {
		name  string
		value *string
	}{
		{"VECTOR_IDENTITY_REF_UTXO", &d.IdentityRef},
		{"VECTOR_IDENTITY_ATTESTATION_REF_UTXO", &d.AttestationRef},
		{"VECTOR_IDENTITY_DELEGATION_REF_UTXO", &d.DelegationRef},
		{"VECTOR_IDENTITY_VAULT_REF_UTXO", &d.VaultRef},
		{"VECTOR_IDENTITY_ESCROW_REF_UTXO", &d.EscrowRef},
		{"VECTOR_IDENTITY_ADVERT_REF_UTXO", &d.AdvertRef},
		{"VECTOR_IDENTITY_MODULE1_REF_UTXO", &d.Module1Ref},
	}
	for _, ref := range refs {
		*ref.value = set(ref.name)
	}
	if len(present) == 0 {
		return nil, nil
	}
	if root == "" || seed == "" {
		missing := seedEnv
		if root == "" {
			missing = rootEnv
		}
		verb := "are"
		if len(present) == 1 {
			verb = "is"
		}
		return nil, fmt.Errorf("%s %s set, but %s is not: set both %s and %s, or no VECTOR_IDENTITY_* variable.",
			strings.Join(present, ", "), verb, missing, rootEnv, seedEnv)
	}
	var rootBytes [32]byte
	if !decodeFixedHex(rootBytes[:], root) {
		return nil, fmt.Errorf("%s must be 64 hex characters (the 32-byte Merkle root).", rootEnv)
	}
	d.LegacyRoot = strings.ToLower(root)
	var err error
	for _, ref := range refs {
		if *ref.value == "" {
			continue
		}
		*ref.value, err = canonicalRef(*ref.value, ref.name)
		if err != nil {
			return nil, err
		}
	}
	if d.AllowlistURL != "" && !validHTTPS(d.AllowlistURL) {
		return nil, fmt.Errorf("%s must be an https URL.", allowlistEnv)
	}
	d.ConfigSeed, err = canonicalRef(seed, seedEnv)
	if err != nil {
		return nil, err
	}
	var policyBytes [28]byte
	if policy != "" && !decodeFixedHex(policyBytes[:], policy) {
		return nil, fmt.Errorf("%s must be 56 hex characters.", policyEnv)
	}
	seedHash, _ := hex.DecodeString(d.ConfigSeed[:64])
	seedIndex, _ := strconv.ParseInt(d.ConfigSeed[65:], 10, 64)
	// Aiken's OutputReference is Constr 0 [transaction ID bytes, output index].
	seedParam := data.NewConstr(0, &data.ByteString{Inner: seedHash}, &data.Integer{Inner: big.NewInt(seedIndex)})
	if err := deriveScripts(&d, &data.ByteString{Inner: rootBytes[:]}, seedParam); err != nil {
		return nil, err
	}
	if policy != "" && !strings.EqualFold(policy, d.IdentityHash) {
		return nil, fmt.Errorf("%s is %s, but %s and %s give the identity policy %s: one of the three values is wrong.",
			policyEnv, strings.ToLower(policy), rootEnv, seedEnv, d.IdentityHash)
	}
	return &d, nil
}

func canonicalRef(value, name string) (string, error) {
	if !outRefPattern.MatchString(value) {
		return "", fmt.Errorf("%s must be <64 hex characters>#<output index>.", name)
	}
	return strings.ToLower(value), nil
}

func decodeFixedHex(dst []byte, value string) bool {
	if len(value) != hex.EncodedLen(len(dst)) {
		return false
	}
	_, err := hex.Decode(dst, []byte(value))
	return err == nil
}

func validHTTPS(value string) bool {
	value = strings.TrimFunc(value, func(r rune) bool { return r <= ' ' })
	value = strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, value)
	scheme, authority, ok := strings.Cut(value, ":")
	if !ok || strings.ToLower(scheme) != "https" {
		return false
	}
	// For a WHATWG special scheme, slashes after the scheme are optional and
	// backslash also separates the authority from the path.
	authority = strings.TrimLeft(authority, `/\`)
	if end := strings.IndexAny(authority, `/\?#`); end >= 0 {
		authority = authority[:end]
	}
	if user := strings.LastIndexByte(authority, '@'); user >= 0 {
		authority = authority[user+1:]
	}
	u, err := url.Parse("https://" + authority)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if strings.HasPrefix(authority, "[") {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return false
		}
	}
	if port := u.Port(); port != "" {
		_, err := strconv.ParseUint(port, 10, 16)
		return err == nil
	}
	return true
}
