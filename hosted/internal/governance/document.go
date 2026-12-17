package governance

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

const (
	filebaseHost     = "s3.filebase.com"
	filebaseTimeout  = 15 * time.Second // PUT and its optional HEAD share this budget.
	maxDocumentBytes = 128 << 10
	maxDocumentDepth = 64
	pendingHash      = "0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	filebaseBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	filebaseHTTP   = func() *http.Client {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.MaxResponseHeaderBytes = 16 << 10
		return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}()
)

type filebase struct {
	access, secret, bucket string
	http                   *http.Client
}

type document struct {
	hash, uri, cid, upload string
}

func draftDocument(kind, text string, hash, uri *string) (document, error) {
	if text == "" {
		if hash == nil || !validHex(*hash, 32) {
			return document{}, fmt.Errorf("%sHash must be 64 hex characters (32 bytes). Provide %sDocument for automatic hashing or %sHash manually.", kind, kind, kind)
		}
		if uri == nil || *uri == "" {
			return document{}, fmt.Errorf("storageUri is required. Provide %sDocument for automatic upload or storageUri manually.", kind)
		}
	}
	// A supplied value, including an empty string, is part of the draft.
	// An automatic document replaces the draft hash and URI after validation.
	d := document{hash: pendingHash, uri: "ipfs://", upload: text}
	if hash != nil {
		d.hash = strings.ToLower(*hash)
	}
	if uri != nil {
		d.uri = *uri
	}
	return d, nil
}

func (f filebase) publish(ctx context.Context, kind string, doc document) (document, error) {
	if doc.upload == "" {
		return doc, nil
	}
	if f.access == "" || f.secret == "" || f.bucket == "" {
		return document{}, errors.New("Filebase not configured. Set FILEBASE_ACCESS_KEY, FILEBASE_SECRET_KEY, and FILEBASE_BUCKET env vars.")
	}
	if !filebaseBucket.MatchString(f.bucket) {
		return document{}, errors.New("FILEBASE_BUCKET must be a Filebase bucket name.")
	}
	body, err := canonicalDocument(doc.upload)
	if err != nil {
		return document{}, err
	}
	doc.hash = common.Blake2b256Hash(body).String()
	ctx, cancel := context.WithTimeout(ctx, filebaseTimeout)
	defer cancel()
	key := kind + "-" + doc.hash[:16] + ".json"
	headers, status, err := f.object(ctx, http.MethodPut, key, body)
	if err != nil {
		return document{}, err
	}
	if status == http.StatusOK {
		doc.cid = headers.Get("X-Amz-Version-Id")
	}
	if doc.cid == "" {
		headers, _, err = f.object(ctx, http.MethodHead, key, nil)
		if err != nil {
			return document{}, err
		}
		doc.cid = headers.Get("X-Amz-Meta-Cid")
	}
	if doc.cid == "" {
		observe.Fail(ctx)
		return document{}, errors.New("Filebase upload succeeded but CID not returned. Check bucket is IPFS-enabled.")
	}
	doc.uri, doc.upload = "ipfs://"+doc.cid, ""
	return doc, nil
}

func (f filebase) object(ctx context.Context, method, key string, body []byte) (http.Header, int, error) {
	defer observe.Upstream(ctx, time.Now())
	// Only the operator's bucket and our deterministic key appear in this
	// fixed, path-style URL. Neither an input URI nor a redirect is followed.
	req, err := http.NewRequestWithContext(ctx, method, "https://"+filebaseHost+"/"+f.bucket+"/"+key, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("Filebase %s: could not make the request", method)
	}
	f.sign(req, body, time.Now().UTC())
	resp, err := f.http.Do(req)
	if err != nil {
		observe.Fail(ctx)
		return nil, 0, fmt.Errorf("Filebase %s: network error", method)
	}
	defer resp.Body.Close() // Only headers are used. Never parse an error body.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		observe.Fail(ctx)
		return nil, 0, fmt.Errorf("Filebase %s: HTTP %d", method, resp.StatusCode)
	}
	return resp.Header, resp.StatusCode, nil
}

// sign uses the S3 Signature V4 header form. The request path is already in
// S3 canonical form: fixed slashes and only unreserved ASCII in each segment.
func (f filebase) sign(req *http.Request, body []byte, now time.Time) {
	const scopeSuffix = "/us-east-1/s3/aws4_request"
	stamp := now.Format("20060102T150405Z")
	day := stamp[:8]
	scope := day + scopeSuffix
	payloadHash := sha256.Sum256(body)
	payload := hex.EncodeToString(payloadHash[:])
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payload)
	headers := "host:" + req.URL.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\n"
	signed := "host;x-amz-content-sha256;x-amz-date"
	if req.Method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
		headers = "content-type:application/json\n" + headers
		signed = "content-type;" + signed
	}
	canonical := req.Method + "\n" + req.URL.EscapedPath() + "\n\n" + headers + "\n" + signed + "\n" + payload
	digest := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(digest[:])
	key := hmac256([]byte("AWS4"+f.secret), day)
	key = hmac256(key, "us-east-1")
	key = hmac256(key, "s3")
	key = hmac256(key, "aws4_request")
	signature := hex.EncodeToString(hmac256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+f.access+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
}

func hmac256(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(text))
	return h.Sum(nil)
}

// The document hash covers JSON.stringify(JSON.parse(text)), not Go's order
// for map keys. Keep insertion order, but put ECMAScript array-index keys
// first, in numeric order. A duplicate updates the value at its first key.
func canonicalDocument(text string) ([]byte, error) {
	if len(text) > maxDocumentBytes {
		return nil, fmt.Errorf("Document exceeds %d bytes.", maxDocumentBytes)
	}
	if !utf8.ValidString(text) || !json.Valid([]byte(text)) {
		return nil, errors.New("Document must be valid JSON.")
	}
	r := jsonSource{text: text}
	value, err := r.value(0)
	if err != nil {
		return nil, err
	}
	return value.appendTo(make([]byte, 0, len(text))), nil
}

type jsonSource struct {
	text string
	i    int
}

type jsonValue struct {
	kind   byte
	scalar string
	items  []jsonValue
	fields []jsonField
}

type jsonField struct {
	key   string
	index uint32 // MaxUint32 is not an ECMAScript array index.
	value jsonValue
}

func (s *jsonSource) space() {
	for s.i < len(s.text) && strings.ContainsRune(" \t\r\n", rune(s.text[s.i])) {
		s.i++
	}
}

// The document has passed the JSON syntax check before this scanner runs.
func (s *jsonSource) value(depth int) (jsonValue, error) {
	s.space()
	v := jsonValue{kind: s.text[s.i]}
	switch v.kind {
	case '{', '[':
		if depth >= maxDocumentDepth {
			return v, fmt.Errorf("Document has more than %d levels of arrays and objects.", maxDocumentDepth)
		}
		s.i++
		s.space()
		end := byte(']')
		if v.kind == '{' {
			end = '}'
		}
		var keys map[string]int
		var hasIndices bool
		for s.text[s.i] != end {
			if v.kind == '[' {
				item, err := s.value(depth + 1)
				if err != nil {
					return v, err
				}
				v.items = append(v.items, item)
			} else {
				key := s.quoted()
				s.space()
				s.i++ // colon
				item, err := s.value(depth + 1)
				if err != nil {
					return v, err
				}
				if index, found := keys[key]; found {
					v.fields[index].value = item
				} else {
					if keys == nil {
						keys = make(map[string]int)
					}
					keys[key] = len(v.fields)
					i := arrayIndex(key[1 : len(key)-1])
					hasIndices = hasIndices || i != math.MaxUint32
					v.fields = append(v.fields, jsonField{key, i, item})
				}
			}
			s.space()
			if s.text[s.i] == ',' {
				s.i++
				s.space()
			}
		}
		s.i++
		if hasIndices {
			slices.SortStableFunc(v.fields, func(a, b jsonField) int { return cmp.Compare(a.index, b.index) })
		}
	case '"':
		v.scalar = s.quoted()
	default:
		start := s.i
		for s.i < len(s.text) && !strings.ContainsRune(" \t\r\n,]}", rune(s.text[s.i])) {
			s.i++
		}
		v.scalar = s.text[start:s.i]
	}
	return v, nil
}

func (s *jsonSource) quoted() string {
	start := s.i
	s.i++
	escaped := false
	for s.text[s.i] != '"' {
		if s.text[s.i] == '\\' {
			escaped = true
			s.i++
		}
		s.i++
	}
	s.i++
	raw := s.text[start:s.i]
	if !escaped {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			out = append(out, raw[i])
			continue
		}
		i++
		switch raw[i] {
		case '/':
			out = append(out, '/')
		case 'u':
			r := codeUnit(raw[i+1 : i+5])
			i += 4
			if r >= 0xd800 && r <= 0xdbff && i+6 < len(raw) && raw[i+1:i+3] == `\u` {
				lo := codeUnit(raw[i+3 : i+7])
				if lo >= 0xdc00 && lo <= 0xdfff {
					out = utf8.AppendRune(out, utf16.DecodeRune(r, lo))
					i += 6
					continue
				}
			}
			out = appendJSONRune(out, r)
		default:
			out = append(out, '\\', raw[i])
		}
	}
	return string(out)
}

func codeUnit(s string) rune {
	n, _ := strconv.ParseUint(s, 16, 16)
	return rune(n)
}

func appendJSONRune(dst []byte, r rune) []byte {
	switch r {
	case '"', '\\':
		return append(dst, '\\', byte(r))
	case '\b':
		return append(dst, '\\', 'b')
	case '\f':
		return append(dst, '\\', 'f')
	case '\n':
		return append(dst, '\\', 'n')
	case '\r':
		return append(dst, '\\', 'r')
	case '\t':
		return append(dst, '\\', 't')
	}
	if r < ' ' || utf16.IsSurrogate(r) {
		const digits = "0123456789abcdef"
		return append(dst, '\\', 'u', digits[r>>12], digits[r>>8&15], digits[r>>4&15], digits[r&15])
	}
	return utf8.AppendRune(dst, r)
}

func arrayIndex(key string) uint32 {
	if len(key) == 0 || len(key) > 10 || len(key) > 1 && key[0] == '0' {
		return math.MaxUint32
	}
	for i := range len(key) {
		if key[i] < '0' || key[i] > '9' {
			return math.MaxUint32
		}
	}
	n, err := strconv.ParseUint(key, 10, 32)
	if err != nil {
		return math.MaxUint32
	}
	return uint32(n)
}

func (v jsonValue) appendTo(dst []byte) []byte {
	switch v.kind {
	case '{':
		dst = append(dst, '{')
		for i, field := range v.fields {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, field.key...)
			dst = append(dst, ':')
			dst = field.value.appendTo(dst)
		}
		return append(dst, '}')
	case '[':
		dst = append(dst, '[')
		for i, item := range v.items {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = item.appendTo(dst)
		}
		return append(dst, ']')
	case '"', 't', 'f', 'n':
		return append(dst, v.scalar...)
	default:
		n, _ := strconv.ParseFloat(v.scalar, 64)
		if math.IsInf(n, 0) {
			return append(dst, "null"...)
		}
		return appendJSNumber(dst, n)
	}
}

func appendJSNumber(dst []byte, n float64) []byte {
	if n == 0 {
		return append(dst, '0')
	}
	if abs := math.Abs(n); abs >= 1e-6 && abs < 1e21 {
		return strconv.AppendFloat(dst, n, 'f', -1, 64)
	}
	dst = strconv.AppendFloat(dst, n, 'e', -1, 64)
	i := len(dst)
	if i >= 4 && dst[i-4] == 'e' && dst[i-3] == '-' && dst[i-2] == '0' {
		dst[i-2] = dst[i-1]
		return dst[:i-1]
	}
	return dst
}
