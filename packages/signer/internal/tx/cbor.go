package tx

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"
)

const (
	uintMajor = iota
	negativeMajor
	bytesMajor
	textMajor
	arrayMajor
	mapMajor
	tagMajor
	simpleMajor
)

const (
	maxDepth = 64
	cborTag  = 24
	setTag   = 258
)

var (
	errCBOR     = errors.New("The transaction is not well-formed CBOR.")
	errDepth    = errors.New("The transaction is nested deeper than 64 levels.")
	errTrailing = errors.New("input was not fully consumed (unrecognised trailing data)")
)

type head struct {
	major      byte
	arg        uint64
	indefinite bool
}

type cursor struct {
	raw []byte
	pos int
}

type span struct{ start, end int }

func (s span) of(raw []byte) []byte { return raw[s.start:s.end] }

func (c *cursor) take(n uint64) ([]byte, bool) {
	if n > uint64(len(c.raw)-c.pos) {
		return nil, false
	}
	start := c.pos
	c.pos += int(n)
	return c.raw[start:c.pos], true
}

func (c *cursor) peek() byte {
	if c.pos < len(c.raw) {
		return c.raw[c.pos]
	}
	return 0
}

func (c *cursor) head() (head, bool) {
	first, ok := c.take(1)
	if !ok {
		return head{}, false
	}
	h := head{major: first[0] >> 5}
	info := first[0] & 31
	switch {
	case info < 24:
		h.arg = uint64(info)
	case info < 28 && h.major != simpleMajor:
		b, ok := c.take(1 << (info - 24))
		if !ok {
			return head{}, false
		}
		for _, v := range b {
			h.arg = h.arg<<8 | uint64(v)
		}
	case info == 31 && h.major >= bytesMajor && h.major <= mapMajor:
		h.indefinite = true
	default:
		return head{}, false
	}
	return h, true
}

func (c *cursor) unsigned() (uint64, bool) {
	h, ok := c.head()
	return h.arg, ok && h.major == uintMajor
}

func unsigned(raw []byte) (uint64, bool) {
	c := cursor{raw: raw}
	n, ok := c.unsigned()
	return n, ok && c.pos == len(raw)
}

func isNull(raw []byte) bool { return len(raw) == 1 && raw[0] == 0xf6 }

// readString borrows a definite string and joins chunks only when the caller
// needs their contents. Each text chunk must be valid UTF-8 on its own.
func (c *cursor) readString(h head, max int, collect bool) ([]byte, bool) {
	read := func(n uint64) ([]byte, bool) {
		if n > uint64(max) {
			return nil, false
		}
		b, ok := c.take(n)
		max -= len(b)
		return b, ok && (h.major != textMajor || utf8.Valid(b))
	}
	if !h.indefinite {
		return read(h.arg)
	}
	var joined []byte
	for c.peek() != 0xff {
		chunk, ok := c.head()
		if !ok || chunk.major != h.major || chunk.indefinite {
			return nil, false
		}
		b, ok := read(chunk.arg)
		if !ok {
			return nil, false
		}
		if collect && len(b) != 0 {
			if joined == nil {
				joined = b[:len(b):len(b)] // append must not overwrite the wire bytes
			} else {
				joined = append(joined, b...)
			}
		}
	}
	c.pos++
	return joined, true
}

func (c *cursor) byteString(max int) ([]byte, bool) {
	h, ok := c.head()
	if !ok || h.major != bytesMajor {
		return nil, false
	}
	return c.readString(h, max, true)
}

func bytesOf(raw []byte, size int) ([]byte, bool) {
	c := cursor{raw: raw}
	b, ok := c.byteString(size)
	return b, ok && len(b) == size && c.pos == len(raw)
}

type sequence struct {
	left       uint64
	indefinite bool
}

func (s sequence) empty(c *cursor) bool {
	return s.left == 0 && (!s.indefinite || c.peek() == 0xff)
}

func (c *cursor) sequence(major byte) (sequence, bool) {
	h, ok := c.head()
	if !ok || h.major != major {
		return sequence{}, false
	}
	minBytes := 1
	if major == mapMajor {
		minBytes = 2
	}
	// No item uses fewer than one byte. Do not allocate based on the header.
	return sequence{left: h.arg, indefinite: h.indefinite}, h.indefinite || h.arg <= uint64((len(c.raw)-c.pos)/minBytes)
}

func (s *sequence) next(c *cursor) bool {
	if s.indefinite {
		if c.peek() == 0xff {
			c.pos++
			return false
		}
		return true
	}
	if s.left == 0 {
		return false
	}
	s.left--
	return true
}

func (c *cursor) set() (sequence, bool) {
	if c.peek()>>5 == tagMajor {
		h, ok := c.head()
		if !ok || h.arg != setTag {
			return sequence{}, false
		}
	}
	return c.sequence(arrayMajor)
}

// walk checks nesting and structure without building a value tree. Tags and
// containers count as levels, including an empty container. When budget is
// set, tag 24 counts its embedded item at the enclosing depth. Bound the
// bytes copied when joining chunks, even for nested tag 24 values.
func (c *cursor) walk(depth int, allowNull bool, budget *int) error {
	initial := c.peek()
	if initial>>5 == arrayMajor || initial>>5 == mapMajor || initial>>5 == tagMajor {
		if depth >= maxDepth {
			return errDepth
		}
	}
	switch major := initial >> 5; major {
	case arrayMajor, mapMajor:
		items, ok := c.sequence(major)
		if !ok {
			return errCBOR
		}
		for items.next(c) {
			if err := c.walk(depth+1, allowNull && major == arrayMajor, budget); err != nil {
				return err
			}
			if major == mapMajor {
				if err := c.walk(depth+1, allowNull, budget); err != nil {
					return err
				}
			}
		}
		return nil
	case tagMajor:
		h, ok := c.head()
		if !ok || !supportedTag(h.arg) {
			return errCBOR
		}
		if h.arg == cborTag && budget != nil {
			wrapped, ok := c.head()
			if !ok || wrapped.major != bytesMajor {
				return errCBOR
			}
			max := len(c.raw)
			if wrapped.indefinite {
				max = *budget
			}
			payload, ok := c.readString(wrapped, max, true)
			if !ok {
				return errCBOR
			}
			if wrapped.indefinite {
				*budget -= len(payload)
			}
			inner := cursor{raw: payload}
			if err := inner.walk(depth+1, false, budget); err != nil {
				return err
			}
			if inner.pos != len(payload) {
				return errTrailing
			}
			return nil
		}
		return c.walk(depth+1, allowNull, budget)
	default:
		h, ok := c.head()
		if !ok {
			return errCBOR
		}
		if major == bytesMajor || major == textMajor {
			_, ok = c.readString(h, len(c.raw), false)
		} else if major == simpleMajor {
			ok = allowNull && initial == 0xf6
		}
		if !ok {
			return errCBOR
		}
		return nil
	}
}

func supportedTag(n uint64) bool {
	switch n {
	case 2, 3, cborTag, 30, 102, setTag, 259:
		return true
	default:
		return n >= 121 && n <= 127 || n >= 1280 && n <= 1400
	}
}

// item is used only after a complete wire scan; embedded CBOR was checked
// during that scan, so there is no need to join its chunks again here.
func (c *cursor) item() []byte {
	start := c.pos
	if c.walk(0, true, nil) != nil {
		return nil
	}
	return c.raw[start:c.pos]
}

func tuple(raw []byte, fields [][]byte) (int, bool) {
	c := cursor{raw: raw}
	items, ok := c.sequence(arrayMajor)
	if !ok {
		return 0, false
	}
	n := 0
	for items.next(&c) {
		if n == len(fields) {
			return 0, false
		}
		fields[n] = c.item()
		if fields[n] == nil {
			return 0, false
		}
		n++
	}
	return n, c.pos == len(raw)
}

type record struct {
	headerEnd  int
	count      uint64
	indefinite bool
}

// readRecord retains raw field spans. Comparing decoded field numbers catches
// duplicates even if they use different CBOR integer widths.
func readRecord(raw []byte, fields []span) (record, bool) {
	c := cursor{raw: raw}
	entries, ok := c.sequence(mapMajor)
	if !ok {
		return record{}, false
	}
	r := record{headerEnd: c.pos, indefinite: entries.indefinite}
	for entries.next(&c) {
		key, ok := c.unsigned()
		if !ok || key >= uint64(len(fields)) || fields[key].end != 0 {
			return record{}, false
		}
		start := c.pos
		if c.item() == nil {
			return record{}, false
		}
		fields[key] = span{start, c.pos}
		r.count++
	}
	return r, c.pos == len(raw)
}

func appendHead(dst []byte, major byte, n uint64) []byte {
	first := major << 5
	switch {
	case n < 24:
		return append(dst, first|byte(n))
	case n < 1<<8:
		return append(dst, first|24, byte(n))
	case n < 1<<16:
		return binary.BigEndian.AppendUint16(append(dst, first|25), uint16(n))
	case n < 1<<32:
		return binary.BigEndian.AppendUint32(append(dst, first|26), uint32(n))
	default:
		return binary.BigEndian.AppendUint64(append(dst, first|27), n)
	}
}
