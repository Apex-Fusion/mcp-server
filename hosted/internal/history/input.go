package history

import (
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	maxMessageBytes = 16_384
	utcSeconds      = "2006-01-02T15:04:05Z"
	assertion       = "assertionMethod"
	authentication  = "authentication"
)

var keyInput = regexp.MustCompile(`^(?:did:vector:[0-9a-f]{64}#[0-9a-f]{56}|[0-9a-fA-F]{56}|[0-9a-fA-F]{64})$`)

type keyRef struct {
	Form      string  `json:"form"`
	Hash      string  `json:"key_hash"`
	PublicKey *string `json:"public_key"`
}

type request struct {
	did, at, purpose   string
	atMS               int64
	message, signature []byte
	key                keyRef
}

func parseRequest(raw json.RawMessage) (request, string) {
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil {
		return request{}, "expected a JSON object"
	}
	did, _ := inputString(input["did"])
	if !agents.CanonicalDID.MatchString(did) {
		return request{}, "did: expected the canonical DID did:vector:<64 lowercase hex>. A legacy DID or a bare identifier is not accepted"
	}
	message, refusal := parseMessage(input["message"], input["message_hex"])
	if refusal != "" {
		return request{}, refusal
	}
	signatureHex, _ := inputString(input["signature_hex"])
	const badSignature = "signature_hex: expected 128 hex characters: an Ed25519 signature of 64 bytes"
	if len(signatureHex) != 128 {
		return request{}, badSignature
	}
	signature, err := hex.DecodeString(signatureHex)
	if err != nil {
		return request{}, badSignature
	}
	key, refusal := parseKey(input["key"], did)
	if refusal != "" {
		return request{}, refusal
	}
	purpose := assertion
	if raw := input["purpose"]; raw != nil {
		purpose, _ = inputString(raw)
		if purpose != assertion && purpose != authentication {
			return request{}, "purpose: expected assertionMethod or authentication"
		}
	}
	at, ok := inputString(input["at"])
	if !ok {
		return request{}, "at: expected a time as YYYY-MM-DDThh:mm:ssZ (UTC, whole seconds)"
	}
	atMS, ok := timeOf(at)
	if !ok {
		return request{}, "at: expected a real date and time as YYYY-MM-DDThh:mm:ssZ (UTC, whole seconds). The gateway cannot resolve a finer time"
	}
	return request{did: did, at: at, purpose: purpose, atMS: atMS, message: message, signature: signature, key: key}, ""
}

func inputString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var text string
	err := json.Unmarshal(raw, &text)
	return text, err == nil
}

func parseMessage(text, messageHex json.RawMessage) ([]byte, string) {
	if text != nil {
		if messageHex != nil {
			return nil, "message: give message or message_hex, not both"
		}
		message, ok := inputString(text)
		if !ok {
			return nil, "message: expected text"
		}
		if message == "" {
			return nil, "message: the message is empty"
		}
		const tooLong = "message: the message is over 16384 bytes"
		if len(message) > maxMessageBytes && utf16Prefix(message, maxMessageBytes) != message {
			return nil, tooLong
		}
		// Go replaces an unpaired surrogate with U+FFFD. Do not verify a
		// signature over bytes other than the ones the caller supplies.
		if strings.ContainsRune(message, utf8.RuneError) && !validJSONText(text) {
			return nil, "message: the text is not valid Unicode. Give the bytes as message_hex"
		}
		if len(message) > maxMessageBytes {
			return nil, tooLong
		}
		return []byte(message), ""
	}
	if messageHex == nil {
		return nil, "message: give the signed message as message (UTF-8 text) or as message_hex"
	}
	message, ok := inputString(messageHex)
	if !ok {
		return nil, "message_hex: expected hex characters"
	}
	if len(message) > 2*maxMessageBytes && utf16Prefix(message, 2*maxMessageBytes) != message {
		return nil, "message_hex: the message is over 16384 bytes"
	}
	if len(message) == 0 || len(message)%2 != 0 {
		return nil, "message_hex: expected an even number of hex characters"
	}
	data, err := hex.DecodeString(message)
	if err != nil {
		return nil, "message_hex: expected an even number of hex characters"
	}
	return data, ""
}

// validJSONText expects a syntactically valid JSON string.
func validJSONText(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case 0xd800 <= unit && unit <= 0xdbff:
			if i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		case 0xdc00 <= unit && unit <= 0xdfff:
			return false
		}
	}
	return true
}

func utf16Prefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for i, r := range text {
		limit -= utf16.RuneLen(r)
		if limit < 0 {
			return text[:i]
		}
	}
	return text
}

func parseKey(raw json.RawMessage, did string) (keyRef, string) {
	value, _ := inputString(raw)
	if !keyInput.MatchString(value) {
		return keyRef{}, "key: expected a verification method id (did:vector:<64 hex>#<56 hex>), a key hash (56 hex) or an Ed25519 public key (64 hex)"
	}
	if owner, hash, hasDID := strings.Cut(value, "#"); hasDID {
		if owner != did {
			return keyRef{}, "key: the verification method id names another DID than did"
		}
		return keyRef{Form: "verification_method", Hash: hash}, ""
	}
	value = strings.ToLower(value)
	if len(value) == 56 {
		return keyRef{Form: "key_hash", Hash: value}, ""
	}
	key, _ := hex.DecodeString(value) // keyInput already checks each digit.
	return keyRef{Form: "public_key", Hash: common.Blake2b224Hash(key).String(), PublicKey: &value}, ""
}

func timeOf(value any) (int64, bool) {
	s, ok := value.(string)
	if !ok || len(s) != len(utcSeconds) {
		return 0, false
	}
	at, err := time.Parse(utcSeconds, s)
	if err != nil || at.Format(utcSeconds) != s {
		return 0, false
	}
	return at.UnixMilli(), true
}
