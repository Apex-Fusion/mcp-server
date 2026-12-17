package jury

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	documentLabel         = 22084
	documentChunkBytes    = 64
	maxDocumentBytes      = 15_000
	maxDocumentFetchBytes = 262_144
	defaultMediaType      = "application/json"
	documentURIPrefix     = "vector-tx:"
	defaultBlockfrostURL  = "https://blockfrost.vector.mainnet.apexfusion.org"
)

var (
	documentBase64    = regexp.MustCompile(`^[A-Za-z0-9+/_-]*={0,2}$`)
	documentBase64URL = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	documentLowerHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
	standardBase64    = strings.NewReplacer("-", "+", "_", "/")
)

func documentHash(raw []byte) string { return common.Blake2b256Hash(raw).String() }

func utf8Text(raw []byte, what string) (string, error) {
	if utf8.Valid(raw) {
		return string(raw), nil
	}
	if what == "" {
		what = "The document"
	}
	return "", fmt.Errorf("%s is not valid UTF-8 text: a document on chain is a UTF-8 byte string (SPEC Section 10.1).", what)
}

func documentBytes(text, base64Text *string, what string) ([]byte, error) {
	if what == "" {
		what = "document"
	}
	if (text == nil) == (base64Text == nil) {
		return nil, fmt.Errorf("Give the %s once: as text or as base64, not both and not neither.", what)
	}
	if text != nil {
		return []byte(*text), nil
	}
	body := strings.TrimSpace(*base64Text)
	if !documentBase64.MatchString(body) {
		return nil, fmt.Errorf("The %s base64 is not valid base64.", what)
	}
	body = standardBase64.Replace(strings.TrimRight(body, "="))
	// Node's Buffer accepts either alphabet, optional padding and a final
	// sextet with no following sextet. That last sextet encodes no byte.
	if len(body)%4 == 1 {
		body = body[:len(body)-1]
	}
	return base64.RawStdEncoding.DecodeString(body)
}

// documentChunks splits valid UTF-8 without cutting a character. Shift a
// boundary that would leave a 0x prefix, which indexers use for byte strings.
func documentChunks(text string) []any {
	chunks := make([]any, 0, (len(text)+documentChunkBytes-1)/documentChunkBytes)
	for start := 0; start < len(text); {
		if strings.HasPrefix(text[start:], "0x") {
			if start == 0 {
				chunks = append(chunks, "0")
				start = 1
				continue
			}
			last := len(chunks) - 1
			endOfPrevious := chunks[last].(string)
			_, n := utf8.DecodeLastRuneInString(endOfPrevious)
			chunks[last] = endOfPrevious[:len(endOfPrevious)-n]
			start -= n
		}
		end := min(start+documentChunkBytes, len(text))
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		chunks = append(chunks, text[start:end])
		start = end
	}
	return chunks
}

func documentMetadata(raw []byte, typ, mediaType string) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, errors.New("The document is empty.")
	}
	if len(raw) > maxDocumentBytes {
		return nil, fmt.Errorf("The document has %d bytes; one transaction carries at most %d. Publish it elsewhere (an https URI) and give its URI and hash instead.", len(raw), maxDocumentBytes)
	}
	text, err := utf8Text(raw, "")
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(text, '\x00') || strings.Contains(text, `\u0000`) {
		return nil, errors.New(`The document contains U+0000 or the JSON escape \u0000, which some chain indexers drop (SPEC Section 10.1); remove it.`)
	}
	if mediaType == "" {
		mediaType = defaultMediaType
	}
	for _, field := range []struct{ value, name string }{{typ, "document type"}, {mediaType, "media type"}} {
		if len(field.value) < 1 || len(field.value) > documentChunkBytes || !utf8.ValidString(field.value) {
			return nil, fmt.Errorf("The %s must be 1 to 64 bytes of text.", field.name)
		}
		if strings.HasPrefix(field.value, "0x") {
			return nil, fmt.Errorf("The %s must not start with 0x (SPEC Section 10.1).", field.name)
		}
	}
	return map[string]any{"v": 1, "t": typ, "m": mediaType, "d": documentChunks(text)}, nil
}

type metadataDocument struct {
	typ, mediaType string
	bytes          []byte
	chunks         int
}

// documentFromMetadata accepts the indexer's no-schema JSON representation.
// Byte strings have the prefix 0x in this representation and are not text.
func documentFromMetadata(value any) (metadataDocument, error) {
	var doc metadataDocument
	m, ok := value.(map[string]any)
	if !ok {
		return doc, errors.New("The label 22084 metadata is not an object { v, t, m, d }.")
	}
	number, _ := m["v"].(json.Number)
	n, _ := number.Float64()
	if n != 1 && m["v"] != 1 {
		version := "undefined"
		if vv, present := m["v"]; present {
			raw, err := json.Marshal(vv)
			if err != nil {
				return doc, err
			}
			version = string(raw)
		}
		return doc, fmt.Errorf("The label 22084 metadata has version %s; this reader knows version 1 (SPEC Section 10.1).", version)
	}
	typ, typeOK := m["t"].(string)
	mediaType, mediaOK := m["m"].(string)
	if !typeOK || !mediaOK {
		return doc, errors.New("The label 22084 metadata has no text type (t) or media type (m).")
	}
	if strings.HasPrefix(typ, "0x") || strings.HasPrefix(mediaType, "0x") {
		return doc, errors.New("The type (t) or the media type (m) of the label 22084 metadata starts with 0x, so the transaction carries no document (SPEC Section 10.1).")
	}
	chunks, ok := m["d"].([]any)
	if !ok {
		return doc, errors.New("The label 22084 metadata has no list of chunks (d).")
	}
	size := 0
	for i, item := range chunks {
		chunk, ok := item.(string)
		if !ok {
			return doc, fmt.Errorf("Chunk %d of the label 22084 metadata is not text.", i)
		}
		if len(chunk) > documentChunkBytes {
			return doc, fmt.Errorf("Chunk %d of the label 22084 metadata has %d bytes, more than %d.", i, len(chunk), documentChunkBytes)
		}
		if strings.HasPrefix(chunk, "0x") {
			return doc, fmt.Errorf("Chunk %d of the label 22084 metadata starts with 0x: it is a byte string or ambiguous, and SPEC Section 10.1 allows only text chunks that do not start with 0x.", i)
		}
		size += len(chunk)
	}
	raw := make([]byte, 0, size)
	for _, chunk := range chunks {
		raw = append(raw, chunk.(string)...)
	}
	return metadataDocument{typ, mediaType, raw, len(chunks)}, nil
}

func documentURI(txHash string) (string, error) {
	if !documentLowerHash.MatchString(txHash) {
		return "", errors.New("A transaction id is 64 lowercase hex characters.")
	}
	bytes, err := hex.DecodeString(txHash)
	if err != nil {
		return "", err
	}
	return documentURIPrefix + base64.RawURLEncoding.EncodeToString(bytes), nil
}

func txHashOfURI(uri string) (string, error) {
	value, ok := strings.CutPrefix(uri, documentURIPrefix)
	if !ok {
		return "", nil
	}
	if !documentBase64URL.MatchString(value) {
		return "", fmt.Errorf("%.80q is not a vector-tx URI: expected vector-tx: and 43 base64url characters (a 32-byte transaction id).", uri)
	}
	bytes, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(bytes) != 32 {
		return "", fmt.Errorf("%.80q does not encode a 32-byte transaction id.", uri)
	}
	return hex.EncodeToString(bytes), nil
}
