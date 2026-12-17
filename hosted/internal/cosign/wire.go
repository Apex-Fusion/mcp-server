package cosign

import (
	"encoding/binary"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

const (
	maxCBORDepth = 64
	setTag       = 258
)

type cborHead struct {
	major      byte
	arg        uint64
	indefinite bool
}

type cursor struct {
	raw []byte
	pos int
}

func (r *cursor) head() (cborHead, bool) {
	if r.pos == len(r.raw) {
		return cborHead{}, false
	}
	initial := r.raw[r.pos]
	r.pos++
	h := cborHead{major: initial >> 5}
	info := initial & 31
	switch {
	case info < 24:
		h.arg = uint64(info)
	case info < 28:
		n := 1 << (info - 24)
		if n > len(r.raw)-r.pos {
			return cborHead{}, false
		}
		for _, b := range r.raw[r.pos : r.pos+n] {
			h.arg = h.arg<<8 | uint64(b)
		}
		r.pos += n
	case info == 31 && h.major >= 2 && h.major <= 5:
		h.indefinite = true
	default:
		return cborHead{}, false
	}
	return h, true
}

func (r *cursor) atBreak() bool { return r.pos < len(r.raw) && r.raw[r.pos] == 0xff }

func (r *cursor) take(n uint64) ([]byte, bool) {
	if n > uint64(len(r.raw)-r.pos) {
		return nil, false
	}
	start := r.pos
	r.pos += int(n)
	return r.raw[start:r.pos], true
}

func (r *cursor) stringBytes(h cborHead, collect bool) ([]byte, bool) {
	if !h.indefinite {
		return r.take(h.arg)
	}
	var joined []byte
	for !r.atBreak() {
		chunk, ok := r.head()
		if !ok || chunk.major != h.major || chunk.indefinite {
			return nil, false
		}
		part, ok := r.take(chunk.arg)
		if !ok {
			return nil, false
		}
		if collect {
			joined = append(joined, part...)
		}
	}
	r.pos++
	return joined, true
}

// Scan before the ledger decoder. Each recursive step into a container or tag
// consumes one level, including when a tag wraps CBOR in a byte string.
// Declared lengths never determine an allocation.
func (r *cursor) skip(depth int, guard bool) bool {
	h, ok := r.head()
	if !ok {
		return false
	}
	switch h.major {
	case 0, 1:
		return true
	case 2, 3:
		_, ok := r.stringBytes(h, false)
		return ok
	case 4, 5:
		if depth == maxCBORDepth {
			return false
		}
		width := uint64(1)
		if h.major == 5 {
			width = 2
		}
		if !h.indefinite && h.arg > uint64(len(r.raw)-r.pos)/width {
			return false
		}
		for i := uint64(0); h.indefinite || i < h.arg; i++ {
			if h.indefinite && r.atBreak() {
				r.pos++
				return true
			}
			if !r.skip(depth+1, guard) || width == 2 && !r.skip(depth+1, guard) {
				return false
			}
		}
		return true
	case 6:
		if depth == maxCBORDepth {
			return false
		}
		if guard && h.arg == 24 && r.pos < len(r.raw) && r.raw[r.pos]>>5 == 2 {
			bstr, ok := r.head()
			if !ok {
				return false
			}
			raw, ok := r.stringBytes(bstr, true)
			if !ok {
				return false
			}
			embedded := cursor{raw: raw}
			return embedded.skip(depth+1, true) && embedded.pos == len(raw)
		}
		return r.skip(depth+1, guard)
	default:
		// Known forbidden body fields never reach a decoder. Scan their
		// structure only, so an anchor with a null still names the field.
		return !guard
	}
}

type span struct{ start, end int }

type rawMap struct {
	span
	headerEnd  int
	entriesEnd int
	count      uint64
	indefinite bool
	keys       uint32
	tracked    span
}

// Read an integer-keyed map just inside the transaction array. Track the
// offset of one value without retaining or re-encoding other entries.
func (r *cursor) readMap(maxKey, track uint64, refused uint32) (rawMap, bool) {
	m := rawMap{span: span{start: r.pos}}
	h, ok := r.head()
	if !ok || h.major != 5 || !h.indefinite && h.arg > uint64(len(r.raw)-r.pos)/2 {
		return rawMap{}, false
	}
	m.headerEnd, m.count, m.indefinite = r.pos, h.arg, h.indefinite
	for i := uint64(0); h.indefinite || i < h.arg; i++ {
		if h.indefinite && r.atBreak() {
			break
		}
		k, ok := r.head()
		if !ok || k.major != 0 || k.arg > maxKey || m.keys&(1<<k.arg) != 0 {
			return rawMap{}, false
		}
		m.keys |= 1 << k.arg
		start := r.pos
		if !r.skip(2, refused&(1<<k.arg) == 0) {
			return rawMap{}, false
		}
		if k.arg == track {
			m.tracked = span{start, r.pos}
		}
	}
	m.entriesEnd = r.pos
	if h.indefinite {
		r.pos++ // the break code that ended the loop
	}
	m.end = r.pos
	return m, true
}

type wireTransaction struct {
	raw        []byte
	body       rawMap
	witnesses  rawMap
	aux        span
	valid      bool
	indefinite bool
}

// Read the body first so the caller can refuse forbidden fields or changed
// bytes without decoding the transaction.
func scanBody(raw []byte) (wireTransaction, bool) {
	r := cursor{raw: raw}
	h, ok := r.head()
	if !ok || h.major != 4 || !h.indefinite && h.arg != 4 {
		return wireTransaction{}, false
	}
	body, ok := r.readMap(22, 23, forbiddenMask)
	if !ok {
		return wireTransaction{}, false
	}
	return wireTransaction{raw: raw, body: body, indefinite: h.indefinite}, true
}

func (w *wireTransaction) scanTail() bool {
	r := cursor{raw: w.raw, pos: w.body.end}
	m, ok := r.readMap(7, 0, 0)
	if !ok || r.pos == len(r.raw) || r.raw[r.pos] != 0xf4 && r.raw[r.pos] != 0xf5 {
		return false
	}
	w.valid = r.raw[r.pos] == 0xf5
	r.pos++
	aux := span{start: r.pos}
	if r.pos < len(r.raw) && r.raw[r.pos] == 0xf6 {
		r.pos++
	} else if !r.skip(1, true) {
		return false
	}
	aux.end = r.pos
	if w.indefinite {
		if !r.atBreak() {
			return false
		}
		r.pos++
	}
	if r.pos != len(r.raw) {
		return false
	}
	w.witnesses, w.aux = m, aux
	return true
}

func (w *wireTransaction) bodyBytes() []byte { return w.raw[w.body.start:w.body.end] }

func (w *wireTransaction) decodeWitnesses() ([]common.VkeyWitness, error) {
	aux := w.raw[w.aux.start:w.aux.end]
	if aux[0] != 0xf6 {
		if _, err := common.DecodeAuxiliaryDataForEra(aux, common.AuxiliaryDataEraConway); err != nil {
			return nil, err
		}
	}
	var set conway.ConwayTransactionWitnessSet
	if err := set.UnmarshalCBOR(w.raw[w.witnesses.start:w.witnesses.end]); err != nil {
		return nil, err
	}
	return set.Vkey(), nil
}

func appendHead(dst []byte, major byte, n uint64) []byte {
	switch {
	case n < 24:
		return append(dst, major<<5|byte(n))
	case n < 1<<8:
		return append(dst, major<<5|24, byte(n))
	case n < 1<<16:
		return binary.BigEndian.AppendUint16(append(dst, major<<5|25), uint16(n))
	default:
		// A transaction can have at most 16,384 bytes. This case cannot
		// occur for the sizes of the witness map or list.
		panic("cosign CBOR count exceeds transaction size")
	}
}

// Append only the checked public key and signature. Retain the original body,
// envelope, all other witness fields and each existing witness's bytes.
func (w *wireTransaction) withWitness(v common.VkeyWitness, existing int) []byte {
	m := w.witnesses
	out := make([]byte, 0, len(w.raw)+110)
	value := m.tracked
	var previous []byte
	if value.end != 0 {
		r := cursor{raw: w.raw[value.start:value.end]}
		h, _ := r.head()
		if h.major == 6 {
			h, _ = r.head()
		}
		end := len(r.raw)
		if h.indefinite {
			end--
		}
		previous = r.raw[r.pos:end]
		out = append(out, w.raw[:value.start]...)
	} else {
		if !m.indefinite {
			out = append(out, w.raw[:m.start]...)
			out = appendHead(out, 5, m.count+1)
			out = append(out, w.raw[m.headerEnd:m.entriesEnd]...)
		} else {
			out = append(out, w.raw[:m.entriesEnd]...)
		}
		out = append(out, 0) // witness map key 0: vkey witnesses
		value.end = m.entriesEnd
	}
	out = appendHead(out, 6, setTag)
	out = appendHead(out, 4, uint64(existing)+1)
	out = append(out, previous...)
	out = append(out, 0x82, 0x58, 32)
	out = append(out, v.Vkey...)
	out = append(out, 0x58, 64)
	out = append(out, v.Signature...)
	return append(out, w.raw[value.end:]...)
}
