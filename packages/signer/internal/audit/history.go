package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"time"
	"unicode/utf8"
)

var errMalformed = errors.New("audit log is malformed")

const (
	jsonSpace = " \t\r\n"
	// This is far more than a transaction can move. Bound the work to
	// parse a malicious amount, without converting amounts to a float.
	maxAmountDigits = 256
)

type history struct {
	prefix         []byte
	hasDiskEntries bool
	cutoff         time.Time
	committed      big.Int
	recent         [5]Entry
	count          int
}

func (l *Log) parse(data []byte, now time.Time) (*history, error) {
	h := &history{cutoff: time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)}
	if data == nil {
		h.prefix = []byte("[")
	} else if err := h.load(data); err != nil {
		return nil, err
	}
	for _, e := range l.pending {
		h.add(e.entry, e.at)
	}
	return h, nil
}

func (h *history) load(data []byte) error {
	if !utf8.Valid(data) {
		return errMalformed
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if token, err := d.Token(); err != nil || token != json.Delim('[') {
		return errMalformed
	}
	for d.More() {
		e, err := readEntry(d)
		if err != nil {
			return err
		}
		at, ok := validEntry(e)
		if !ok {
			return errMalformed
		}
		h.add(e, at)
	}
	if token, err := d.Token(); err != nil || token != json.Delim(']') {
		return errMalformed
	}
	end := d.InputOffset()
	if len(bytes.Trim(data[end:], jsonSpace)) != 0 {
		return errMalformed
	}
	// Keep the original entries, including fields unknown to this version.
	h.prefix = bytes.TrimRight(data[:end-1], jsonSpace)
	h.hasDiskEntries = h.count != 0
	return nil
}

func (h *history) add(e Entry, at time.Time) {
	if e.Decision == "signed" && !at.Before(h.cutoff) {
		var amount big.Int
		amount.SetString(e.NetOutflowLovelace, 10)
		h.committed.Add(&h.committed, &amount)
	}
	h.recent[h.count%len(h.recent)] = e
	h.count++
}

func (h *history) snapshot() Snapshot {
	recent := make([]Entry, min(h.count, len(h.recent)))
	for i := range recent {
		recent[i] = h.recent[(h.count-1-i)%len(h.recent)]
	}
	return Snapshot{Committed: &h.committed, Recent: recent}
}

func validEntry(e Entry) (time.Time, bool) {
	if (e.Decision != "signed" && e.Decision != "refused") || e.TxHash == "" || e.AssetMovements < 0 {
		return time.Time{}, false
	}
	if len(e.NetOutflowLovelace) == 0 || len(e.NetOutflowLovelace) > maxAmountDigits {
		return time.Time{}, false
	}
	for i := range len(e.NetOutflowLovelace) {
		if c := e.NetOutflowLovelace[i]; c < '0' || c > '9' {
			return time.Time{}, false
		}
	}
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	return at, err == nil
}

// A known field must occur at most once. In particular, one decision or
// amount must not silently override another in an ambiguous entry.
func readEntry(d *json.Decoder) (Entry, error) {
	const (
		timestamp = 1 << iota
		txHash
		decision
		outflow
		assetMovements
		reason
		rule
		required = timestamp | txHash | decision | outflow | assetMovements
	)
	var e Entry
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return Entry{}, errMalformed
	}
	var seen uint8
	for d.More() {
		name, err := d.Token()
		if err != nil {
			return Entry{}, errMalformed
		}
		var bit uint8
		var dst *string
		switch name {
		case "timestamp":
			bit, dst = timestamp, &e.Timestamp
		case "txHash":
			bit, dst = txHash, &e.TxHash
		case "decision":
			bit, dst = decision, &e.Decision
		case "netOutflowLovelace":
			bit, dst = outflow, &e.NetOutflowLovelace
		case "assetMovements":
			bit = assetMovements
		case "reason":
			bit, dst = reason, &e.Reason
		case "rule":
			bit, dst = rule, &e.Rule
		default:
			if err := d.Decode(&discardValue{}); err != nil {
				return Entry{}, errMalformed
			}
			continue
		}
		if seen&bit != 0 {
			return Entry{}, errMalformed
		}
		seen |= bit
		value, err := d.Token()
		if err != nil {
			return Entry{}, errMalformed
		}
		if dst == nil {
			number, ok := value.(json.Number)
			if !ok {
				return Entry{}, errMalformed
			}
			e.AssetMovements, err = strconv.Atoi(number.String())
			if err != nil {
				return Entry{}, errMalformed
			}
		} else {
			text, ok := value.(string)
			if !ok {
				return Entry{}, errMalformed
			}
			*dst = text
		}
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') || seen&required != required {
		return Entry{}, errMalformed
	}
	return e, nil
}

type discardValue struct{}

func (*discardValue) UnmarshalJSON([]byte) error { return nil }
