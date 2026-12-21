package audit

import (
	"bufio"
	"errors"
	"math/big"
	"strings"
	"time"
)

const (
	watermarkSuffix = ".watermark"
	// A 32 MiB log cannot hold 10^8 entries. Their total can add up
	// to eight digits beyond the per-entry bound.
	maxWatermarkBytes = len(time.DateOnly) + 1 + maxAmountDigits + 8 + 1
)

var (
	errWatermark      = errors.New("audit log spend marker is unreadable or malformed")
	errWatermarkWrite = errors.New("audit log spend marker could not be durably recorded")
)

// A watermark is a lower bound, not a replacement for a readable history.
// It covers published spend only; pending decisions still reside in the Log.
type watermark struct {
	day       time.Time
	committed big.Int
}

func (l *Log) observe(day time.Time, committed *big.Int) {
	if committed.Sign() > 0 && (day.After(l.observed.day) ||
		day.Equal(l.observed.day) && committed.Cmp(&l.observed.committed) > 0) {
		l.observed.day = day
		l.observed.committed.Set(committed)
	}
}

func (mark *watermark) check(h *history) error {
	if mark.committed.Sign() == 0 {
		return nil
	}
	if h.cutoff.Before(mark.day) {
		return errClock
	}
	if h.cutoff.Equal(mark.day) && h.committed.Cmp(&mark.committed) < 0 {
		return errHistoryLost
	}
	return nil
}

func readWatermark(path string) (watermark, error) {
	data, err := readFile(path+watermarkSuffix, maxWatermarkBytes)
	if err != nil {
		return watermark{}, errWatermark
	}
	if data == nil {
		return watermark{}, nil
	}
	record, ok := strings.CutSuffix(string(data), "\n")
	date, total, split := strings.Cut(record, " ")
	day, err := time.Parse(time.DateOnly, date)
	if !ok || !split || err != nil || total == "" {
		return watermark{}, errWatermark
	}
	for i := range len(total) {
		if total[i] < '0' || total[i] > '9' {
			return watermark{}, errWatermark
		}
	}
	mark := watermark{day: day}
	if _, ok := mark.committed.SetString(total, 10); !ok {
		return watermark{}, errWatermark
	}
	return mark, nil
}

func saveWatermark(path string, old watermark, day time.Time, committed *big.Int) error {
	if !old.day.IsZero() && (committed.Sign() == 0 || day.Equal(old.day) && committed.Cmp(&old.committed) == 0) {
		return nil
	}
	// Only publish the floor after the log is durable. No signature can
	// leave the process until both files are durable.
	// Replace only a marker we actually read while holding this lock.
	_, err := publishFile(path+watermarkSuffix, path+tempSuffix, !old.day.IsZero(), func(w *bufio.Writer) error {
		_, err := w.WriteString(day.Format(time.DateOnly) + " " + committed.String() + "\n")
		return err
	})
	if err != nil {
		return errWatermarkWrite
	}
	return nil
}
