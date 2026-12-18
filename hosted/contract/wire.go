package contract

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// wireReader walks JSON that has passed json.Valid. Its slices borrow the
// request bytes so validation never has to re-encode an unchanged value.
type wireReader struct {
	raw      json.RawMessage
	pos      int
	overflow *bool
}

type wireMember struct {
	key, value json.RawMessage
}

func (r *wireReader) next() byte {
	for r.pos < len(r.raw) {
		switch c := r.raw[r.pos]; c {
		case ' ', '\t', '\n', '\r':
			r.pos++
		default:
			return c
		}
	}
	return 0
}

func (r *wireReader) quoted() json.RawMessage {
	start := r.pos
	for r.pos++; ; r.pos++ {
		switch r.raw[r.pos] {
		case '\\':
			r.pos++
		case '"':
			r.pos++
			return r.raw[start:r.pos]
		}
	}
}

func (r *wireReader) value() json.RawMessage {
	r.next()
	start, depth := r.pos, 0
	for {
		switch r.raw[r.pos] {
		case '"':
			r.quoted()
		case '{', '[':
			depth++
			r.pos++
		case '}', ']':
			depth--
			r.pos++
		case ' ', '\t', '\n', '\r', ':', ',':
			r.pos++
		case 't', 'n':
			r.pos += 4
		case 'f':
			r.pos += 5
		default:
			r.number()
		}
		if depth == 0 {
			return r.raw[start:r.pos]
		}
	}
}

func (r *wireReader) number() {
	start := r.pos
	exponent := false
	for r.pos < len(r.raw) {
		c := r.raw[r.pos]
		if c == 'e' || c == 'E' {
			exponent = true
		} else if (c < '0' || c > '9') && c != '-' && c != '+' && c != '.' {
			break
		}
		r.pos++
	}
	// Keep the generic decoder's range refusal even in a stripped subtree.
	if r.overflow != nil && !*r.overflow && (exponent || r.pos-start > 308) {
		_, err := strconv.ParseFloat(string(r.raw[start:r.pos]), 64)
		*r.overflow = err != nil
	}
}

func wireString(raw json.RawMessage) string {
	content := raw[1 : len(raw)-1]
	if bytes.IndexByte(content, '\\') < 0 && utf8.Valid(content) {
		return string(content)
	}
	var decoded string
	_ = json.Unmarshal(raw, &decoded)
	return decoded
}
