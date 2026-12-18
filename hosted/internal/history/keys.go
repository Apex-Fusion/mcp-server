package history

import (
	"encoding/hex"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/btcsuite/btcd/btcutil/base58"
)

const (
	maxListedKeys  = 16
	maxBase58Chars = 64
)

var relationships = [...]string{authentication, assertion, "capabilityInvocation", "capabilityDelegation"}

type listedKey struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Purposes []string `json:"purposes"`
	Given    bool     `json:"given"`
}

type multikey struct {
	kind   string
	public []byte
}

func readMultikey(value any) multikey {
	text, _ := value.(string)
	if len(text) < 2 || len(text) > maxBase58Chars+1 || text[0] != 'z' {
		return multikey{kind: "unknown"}
	}
	bytes := base58.Decode(text[1:])
	switch {
	case len(bytes) == 34 && bytes[0] == 0xed && bytes[1] == 0x01:
		return multikey{kind: "Ed25519", public: bytes[2:]}
	case len(bytes) == 35 && bytes[0] == 0x80 && bytes[1] == 0x24:
		return multikey{kind: "P-256"}
	default:
		return multikey{kind: "unknown"}
	}
}

// A fragment in a relationship refers to the DID's full method ID. A fragment
// written as a method ID itself does not qualify as that full ID.
type methodID struct {
	text        string
	didFragment bool
}

func idOf(id, didPrefix string) methodID {
	if strings.HasPrefix(id, didPrefix) {
		return methodID{text: id[len(didPrefix)-1:], didFragment: true}
	}
	return methodID{text: id}
}

type uses uint8

func (u uses) names() []string {
	names := []string{}
	for i, relationship := range relationships {
		if u&(1<<i) != 0 {
			names = append(names, relationship)
		}
	}
	return names
}

func (u uses) has(purpose string) bool {
	for i, relationship := range relationships {
		if relationship == purpose {
			return u&(1<<i) != 0
		}
	}
	return false
}

func (r *result) checkKey(req request, doc map[string]any) string {
	prefix := req.did + "#"
	fragment := "#" + req.key.Hash
	wanted := methodID{text: fragment, didFragment: true}
	known := make(map[methodID]uses, maxListedKeys+1)
	known[wanted] = 0
	type method struct {
		id     methodID
		values map[string]any
	}
	var shown [maxListedKeys]method
	var selected map[string]any
	count, matches := 0, 0
	methods, _ := doc["verificationMethod"].([]any)
	for _, entry := range methods {
		m, _ := entry.(map[string]any)
		id, ok := m["id"].(string)
		if !ok {
			continue
		}
		ref := idOf(id, prefix)
		if ref == wanted {
			selected = m
			matches++
		}
		if count < len(shown) {
			shown[count] = method{id: ref, values: m}
			known[ref] = 0
		}
		count++
	}

	// Keep relationship facts only for the shown methods and the requested
	// method. A gateway can send many extra methods and references.
	for i, relationship := range relationships {
		refs, _ := doc[relationship].([]any)
		for _, entry := range refs {
			id, ok := entry.(string)
			if !ok {
				continue
			}
			ref := idOf(id, prefix)
			if strings.HasPrefix(id, "#") {
				ref.didFragment = true
			}
			if u, ok := known[ref]; ok {
				known[ref] = u | (1 << i)
			}
		}
	}
	visible := min(count, len(shown))
	r.MoreKeys = count - visible
	r.ListedKeys = make([]listedKey, 0, visible)
	var selectedKey multikey
	for _, m := range shown[:visible] {
		key := readMultikey(m.values["publicKeyMultibase"])
		given := m.id == wanted
		if given {
			selectedKey = key
		}
		r.ListedKeys = append(r.ListedKeys, listedKey{
			ID: or(clean(m.id.text, 80), ""), Type: key.kind, Purposes: known[m.id].names(), Given: given,
		})
	}

	switch {
	case matches == 0:
		r.record(keyListed, "fail", "key_not_listed", "The version lists no key "+req.key.Hash+".")
		return "the version does not list the key"
	case matches > 1:
		r.record(keyListed, "unknown", "answer_unreadable", "The version lists the key "+req.key.Hash+" more than once, so the tool cannot decide.")
		return "the gateway answer lists the key twice"
	}
	if u := known[wanted]; !u.has(req.purpose) {
		purposes := "no purpose"
		if u != 0 {
			purposes = strings.Join(u.names(), ", ")
		}
		r.record(keyListed, "fail", "purpose_missing", "The version lists the key, but not for "+req.purpose+". It lists the key for: "+purposes+".")
		return "the key is not listed for the purpose"
	}
	if selected["controller"] != req.did || selected["type"] != "Multikey" {
		r.record(keyListed, "unknown", "answer_unreadable", "The method that the version lists for the key is not a Multikey method of this DID (its type is not Multikey, or its controller is missing or is not the DID), so the tool cannot decide.")
		return "the listed method is not a method that the tool reads"
	}
	r.record(keyListed, "pass", "", "The version lists the key "+fragment+" for "+req.purpose+".")

	if selectedKey.kind == "" {
		selectedKey = readMultikey(selected["publicKeyMultibase"])
	}
	switch selectedKey.kind {
	case "P-256":
		r.record(keyMatches, "unknown", "key_type_unsupported", "The listed key is a P-256 key. The tool checks Ed25519 signatures only, so it cannot decide.")
		return "the listed key is not an Ed25519 key"
	case "unknown":
		r.record(keyMatches, "unknown", "answer_unreadable", "The document gives a public key that the tool cannot read, so the tool cannot decide.")
		return "the listed key cannot be read"
	}
	listed := hex.EncodeToString(selectedKey.public)
	if req.key.PublicKey != nil && *req.key.PublicKey != listed {
		r.showListedKey(listed)
		r.record(keyMatches, "fail", "key_differs", "The version lists another public key under the id of the key that you gave. It does not list the public key that you gave.")
		return "the listed key is not the given key"
	}
	if req.key.PublicKey == nil {
		if common.Blake2b224Hash(selectedKey.public).String() != req.key.Hash {
			r.record(keyMatches, "unknown", "answer_unreadable", "The public key in the document does not match the key hash in its id, so the tool cannot decide.")
			return "the gateway answer is not consistent"
		}
		r.record(keyMatches, "pass", "", "The public key in the document hashes to the key hash that you gave.")
	} else {
		// The request already computed the hash from these same key bytes.
		r.record(keyMatches, "pass", "", "The public key in the document is the public key that you gave.")
	}
	r.showListedKey(listed)
	if outbound.Verify(selectedKey.public, req.signature, req.message) {
		r.record(signatureCheck, "pass", "", "The Ed25519 signature verifies over the message with the listed key.")
	} else {
		r.record(signatureCheck, "fail", "signature_mismatch", "The Ed25519 signature does not verify over the message with the listed key.")
	}
	return "an earlier check did not pass"
}
