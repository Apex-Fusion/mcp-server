package marketplace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// WirePayload is the exact message array sent to a template supplier.
func WirePayload(payload string) string { return string(postWirePayload(payload)) }

func postWirePayload(payload string) []byte {
	wire := make([]byte, 0, len(payload)+30)
	wire = append(wire, `[{"content":`...)
	wire = postAppendJSONString(wire, payload)
	return append(wire, `,"role":"user"}]`...)
}

func PromptHash(payload string) string { return postSHA256(postWirePayload(payload)) }

// RequestSpecHash commits the capability, model and maximum output tokens.
func RequestSpecHash(a Advert) string {
	wire := make([]byte, 0, len(a.Capability)+len(a.Model)+80)
	wire = append(wire, `{"capability_id":`...)
	wire = postAppendJSONString(wire, a.Capability)
	wire = append(wire, `,"max_output_tokens":`...)
	wire = strconv.AppendInt(wire, a.MaxOutputTokens, 10)
	wire = append(wire, `,"model":`...)
	wire = postAppendJSONString(wire, a.Model)
	return postSHA256(append(wire, '}'))
}

func postSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Payload preserves all JS UTF-16 code units, even a lone surrogate in a JSON
// escape. Store lone surrogates as WTF-8; never send those bytes directly.
type Payload string

func (p *Payload) UnmarshalJSON(raw []byte) error {
	if len(raw) < 2 || raw[0] != '"' {
		return errors.New("payload must be a string")
	}
	if !bytes.Contains(raw, []byte(`\ud`)) && !bytes.Contains(raw, []byte(`\uD`)) && utf8.Valid(raw) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		*p = Payload(s)
		return nil
	}
	// The JSON parser has checked the syntax. Keep lone surrogates even
	// when a caller parses an inner string that already contains WTF-8.
	b := make([]byte, 0, len(raw)-2)
	end := len(raw) - 1
	for i := 1; i < end; i++ {
		c := raw[i]
		if c >= utf8.RuneSelf {
			if c == 0xed && i+3 <= end && postSurrogate(string(raw[i:i+3])) != 0 {
				b = append(b, raw[i:i+3]...)
				i += 2
				continue
			}
			r, n := utf8.DecodeRune(raw[i:end])
			if r == utf8.RuneError && n == 1 {
				b = utf8.AppendRune(b, r)
			} else {
				b = append(b, raw[i:i+n]...)
			}
			i += n - 1
			continue
		}
		if c != '\\' {
			b = append(b, c)
			continue
		}
		i++
		switch c = raw[i]; c {
		case 'b':
			b = append(b, '\b')
		case 'f':
			b = append(b, '\f')
		case 'n':
			b = append(b, '\n')
		case 'r':
			b = append(b, '\r')
		case 't':
			b = append(b, '\t')
		case 'u':
			u, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			i += 4
			if u >= 0xd800 && u <= 0xdbff && i+6 < end && raw[i+1] == '\\' && raw[i+2] == 'u' {
				v, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
				if v >= 0xdc00 && v <= 0xdfff {
					b = utf8.AppendRune(b, utf16.DecodeRune(rune(u), rune(v)))
					i += 6
					continue
				}
			}
			if u >= 0xd800 && u <= 0xdfff {
				b = append(b, 0xed, byte(0x80|(u>>6)&0x3f), byte(0x80|u&0x3f))
			} else {
				b = utf8.AppendRune(b, rune(u))
			}
		default:
			b = append(b, c)
		}
	}
	*p = Payload(b)
	return nil
}

func (p Payload) MarshalJSON() ([]byte, error) {
	return postAppendRawJSONString(make([]byte, 0, len(p)+2), string(p)), nil
}

func postSurrogate(s string) uint16 {
	if len(s) >= 3 && s[0] == 0xed && s[1] >= 0xa0 && s[1] < 0xc0 && s[2]&0xc0 == 0x80 {
		return 0xd000 | uint16(s[1]&0x3f)<<6 | uint16(s[2]&0x3f)
	}
	return 0
}

func postAppendJSONString(dst []byte, s string) []byte {
	return postAppendRawJSONString(dst, postNFC(s))
}

// postAppendRawJSONString uses JSON.stringify escapes, without escaping HTML
// or the Unicode line and paragraph separators.
func postAppendRawJSONString(dst []byte, s string) []byte {
	const digits = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		u := uint16(c)
		escape := byte(0)
		last := i
		switch c {
		case '"', '\\':
			escape = c
		case '\n':
			escape = 'n'
		case '\t':
			escape = 't'
		case '\r':
			escape = 'r'
		case '\b':
			escape = 'b'
		case '\f':
			escape = 'f'
		default:
			if c >= 0x20 {
				if c != 0xed {
					continue
				}
				u = postSurrogate(s[i:])
				if u == 0 {
					continue
				}
				last += 2
			}
		}
		dst = append(dst, s[start:i]...)
		dst = append(dst, '\\')
		if escape != 0 {
			dst = append(dst, escape)
		} else {
			dst = append(dst, 'u', digits[u>>12], digits[(u>>8)&15], digits[(u>>4)&15], digits[u&15])
		}
		i, start = last, last+1
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

func postNFC(s string) string {
	if !utf8.ValidString(s) {
		// WTF-8 can carry lone surrogates. They are boundaries for NFC.
		var out strings.Builder
		out.Grow(len(s))
		start := 0
		for i := 0; i < len(s); i++ {
			if postSurrogate(s[i:]) != 0 {
				out.WriteString(postNFCValid(s[start:i]))
				out.WriteString(s[i : i+3])
				i += 2
				start = i + 1
			}
		}
		out.WriteString(postNFCValid(s[start:]))
		return out.String()
	}
	return postNFCValid(s)
}

func postNFCValid(s string) string {
	n := norm.NFC.String(s)
	if !strings.ContainsRune(n, '\u034f') || strings.Count(n, "\u034f") == strings.Count(s, "\u034f") {
		return n
	}
	// x/text inserts CGJ when a combining run exceeds its stream-safe
	// limit. JS NFC does not. Order and compose only on this uncommon path.
	return postNFCUnbounded(s)
}

func postNFCUnbounded(s string) string {
	type unit struct {
		r   rune
		ccc uint8
	}
	var seq []unit
	run := 0
	sortRun := func() {
		slices.SortStableFunc(seq[run:], func(a, b unit) int { return int(a.ccc) - int(b.ccc) })
	}
	for _, r := range s {
		for _, d := range norm.NFD.String(string(r)) {
			ccc := norm.NFD.PropertiesString(string(d)).CCC()
			if ccc == 0 {
				sortRun()
				run = len(seq) + 1
			}
			seq = append(seq, unit{d, ccc})
		}
	}
	sortRun()
	starter, n := -1, 0
	var prev uint8
	for _, u := range seq {
		if starter >= 0 && (prev < u.ccc || prev == 0) {
			pair := norm.NFC.String(string([]rune{seq[starter].r, u.r}))
			if r, size := utf8.DecodeRuneInString(pair); size == len(pair) {
				seq[starter].r = r
				continue
			}
		}
		if u.ccc == 0 {
			starter = n
		}
		prev = u.ccc
		seq[n] = u
		n++
	}
	var out strings.Builder
	out.Grow(len(s))
	for _, u := range seq[:n] {
		out.WriteRune(u.r)
	}
	return out.String()
}
