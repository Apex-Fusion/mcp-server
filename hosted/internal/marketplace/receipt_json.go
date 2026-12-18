package marketplace

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// JSON.parse preserves property order and lone UTF-16 surrogates. In Go
// strings below, a lone surrogate uses its three-byte WTF-8 encoding until
// there is a choice between the JSON escape and the UTF-8 replacement rune.
type jobObject struct {
	keys   []string
	values map[string]any
}

func (o *jobObject) set(key string, value any) {
	if o.values == nil {
		o.values = make(map[string]any)
	}
	if _, exists := o.values[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

func (o *jobObject) text(key string) (string, bool) {
	if o == nil {
		return "", false
	}
	s, ok := o.values[key].(string)
	return s, ok
}

func (o *jobObject) MarshalJSON() ([]byte, error) {
	return appendJobJSON(nil, o, false), nil
}

// The standard validator checks the grammar and nesting limit. This walk
// retains the two properties encoding/json's generic decoder does not.
func parseJobJSON(text string) (any, bool) {
	if !json.Valid([]byte(text)) {
		return nil, false
	}
	p := jobJSONReader{text: text}
	return p.value(), true
}

type jobJSONReader struct {
	text string
	i    int
}

func (p *jobJSONReader) next() byte {
	for p.i < len(p.text) {
		switch p.text[p.i] {
		case ' ', '\n', '\r', '\t':
			p.i++
		default:
			return p.text[p.i]
		}
	}
	return 0
}

func (p *jobJSONReader) value() any {
	switch p.next() {
	case '{':
		p.i++
		obj := &jobObject{}
		if p.next() != '}' {
			for {
				key := p.quoted()
				p.next() // colon
				p.i++
				obj.set(key, p.value())
				if p.next() == '}' {
					break
				}
				p.i++
				p.next() // the next key
			}
		}
		p.i++
		return obj
	case '[':
		p.i++
		var vals []any
		if p.next() != ']' {
			for {
				vals = append(vals, p.value())
				if p.next() == ']' {
					break
				}
				p.i++
			}
		}
		p.i++
		return vals
	case '"':
		return p.quoted()
	case 't':
		p.i += len("true")
		return true
	case 'f':
		p.i += len("false")
		return false
	case 'n':
		p.i += len("null")
		return nil
	default:
		start := p.i
		for p.i < len(p.text) && strings.IndexByte("0123456789eE+.-", p.text[p.i]) >= 0 {
			p.i++
		}
		return json.Number(p.text[start:p.i])
	}
}

func (p *jobJSONReader) quoted() string {
	start := p.i
	escaped := false
	p.i++
	for p.text[p.i] != '"' {
		if p.text[p.i] == '\\' {
			escaped = true
			p.i++ // the escaped character cannot close the string
		}
		p.i++
	}
	p.i++
	if escaped {
		var value Payload
		// The source passed json.Valid before the walk.
		_ = value.UnmarshalJSON([]byte(p.text[start:p.i]))
		return string(value)
	}
	return p.text[start+1 : p.i-1]
}

func jobSurrogate(r rune) string {
	return string([]byte{0xed, byte(0x80 | (r>>6)&0x3f), byte(0x80 | r&0x3f)})
}

func jobRune(s string) (rune, int) {
	if r := postSurrogate(s); r != 0 {
		return rune(r), 3
	}
	return utf8.DecodeRuneInString(s)
}

func jobUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	start := 0
	for i := 0; i < len(s); {
		r, n := jobRune(s[i:])
		if utf16.IsSurrogate(r) {
			b.WriteString(s[start:i])
			// Concatenating supplier text parts can join a pair that was
			// previously isolated. A lone surrogate gets one U+FFFD.
			lo := postSurrogate(s[i+n:])
			if r >= 0xd800 && r <= 0xdbff && lo >= 0xdc00 && lo <= 0xdfff {
				b.WriteRune(utf16.DecodeRune(r, rune(lo)))
				n += 3
			} else {
				b.WriteRune(utf8.RuneError)
			}
			start = i + n
		}
		i += n
	}
	b.WriteString(s[start:])
	return b.String()
}

func jobCanonicalObject(v *jobObject) *jobObject {
	keys := slices.Clone(v.keys)
	slices.SortFunc(keys, jobStringOrder)
	for _, k := range keys {
		if k == "__proto__" || postNFC(k) != k {
			// The supplier sorts names before NFC, then assigns to a
			// JavaScript object. Collisions keep the later value; the
			// prototype setter is not an own property.
			ordered := &jobObject{keys: make([]string, 0, len(keys)), values: make(map[string]any, len(keys))}
			for _, k := range keys {
				if name := postNFC(k); name != "__proto__" {
					ordered.set(name, v.values[k])
				}
			}
			return ordered
		}
	}
	return &jobObject{keys: keys, values: v.values}
}

type jobCodeUnits struct {
	s   string
	low rune
}

func (c *jobCodeUnits) next() rune {
	if c.low != 0 {
		r := c.low
		c.low = 0
		return r
	}
	if c.s == "" {
		return -1
	}
	r, n := jobRune(c.s)
	c.s = c.s[n:]
	if r > 0xffff {
		r, c.low = utf16.EncodeRune(r)
	}
	return r
}

func jobStringOrder(a, b string) int {
	x, y := jobCodeUnits{s: a}, jobCodeUnits{s: b}
	for {
		l, r := x.next(), y.next()
		if l != r || l == -1 {
			return cmp.Compare(l, r)
		}
	}
}

func jobArrayIndex(k string) uint64 {
	const nonIndex = 1<<32 - 1
	if k == "" || len(k) > 10 || len(k) > 1 && k[0] == '0' {
		return nonIndex
	}
	if i, err := strconv.ParseUint(k, 10, 32); err == nil {
		return i
	}
	return nonIndex
}

func jobKeyOrder(keys []string) []string {
	for _, k := range keys {
		if jobArrayIndex(k) < 1<<32-1 {
			ordered := slices.Clone(keys)
			slices.SortStableFunc(ordered, func(a, b string) int { return cmp.Compare(jobArrayIndex(a), jobArrayIndex(b)) })
			return ordered
		}
	}
	return keys
}

func appendJobJSON(dst []byte, value any, canonical bool) []byte {
	switch v := value.(type) {
	case *jobObject:
		if canonical {
			v = jobCanonicalObject(v)
		}
		dst = append(dst, '{')
		for i, k := range jobKeyOrder(v.keys) {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = postAppendRawJSONString(dst, k)
			dst = appendJobJSON(append(dst, ':'), v.values[k], canonical)
		}
		return append(dst, '}')
	case []any:
		dst = append(dst, '[')
		for i, entry := range v {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = appendJobJSON(dst, entry, canonical)
		}
		return append(dst, ']')
	case string:
		if canonical {
			return postAppendJSONString(dst, v)
		}
		return postAppendRawJSONString(dst, v)
	case json.Number:
		x, _ := v.Float64()
		if math.IsInf(x, 0) {
			return append(dst, "null"...)
		}
		return appendJobNumber(dst, x)
	case bool:
		return strconv.AppendBool(dst, v)
	default:
		return append(dst, "null"...)
	}
}

func appendJobNumber(dst []byte, x float64) []byte {
	if x == 0 {
		return append(dst, '0') // both signs of zero stringify as "0"
	}
	xAbs := math.Abs(x)
	if xAbs >= 1e-6 && xAbs < 1e21 {
		return strconv.AppendFloat(dst, x, 'f', -1, 64)
	}
	dst = strconv.AppendFloat(dst, x, 'e', -1, 64)
	i := len(dst)
	if dst[i-4] == 'e' && dst[i-2] == '0' {
		dst[i-2] = dst[i-1] // JavaScript omits the leading zero in the exponent.
		dst = dst[:i-1]
	}
	return dst
}
