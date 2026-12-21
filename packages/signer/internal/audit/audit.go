package audit

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

const (
	maxLogBytes     = 32 << 20
	maxEntryBytes   = 64 << 10
	maxPendingBytes = 1 << 20
	lockWait        = 5 * time.Second
	timestampForm   = "2006-01-02T15:04:05.000Z"
)

var (
	errRead         = errors.New("audit log is unreadable")
	errLock         = errors.New("audit log lock failed")
	errNotRegular   = errors.New("audit path is not a regular file")
	errWrite        = errors.New("audit log write failed (entry kept in memory only, not persisted)")
	errSync         = errors.New("audit log write failed: could not sync the replacement")
	errLogTooLarge  = errors.New("audit log exceeds its size limit")
	errPendingFull  = errors.New("audit log has too many unrecorded entries")
	errInvalidEntry = errors.New("invalid audit entry")
	errHistoryLost  = errors.New("audit log or its committed spend is missing")
	errDayChanged   = errors.New("audit log UTC day changed during the request")
	errClock        = errors.New("audit log has committed spend from a later UTC day")
)

// ErrUninitialized means a required log is absent with no evidence of prior use.
var ErrUninitialized = errors.New("audit log has not been initialized")

type Entry struct {
	Timestamp          string `json:"timestamp"`
	TxHash             string `json:"txHash"`
	Decision           string `json:"decision"`
	NetOutflowLovelace string `json:"netOutflowLovelace"`
	Reason             string `json:"reason,omitempty"`
	Rule               string `json:"rule,omitempty"`
	AssetMovements     int    `json:"assetMovements"`
}

type Snapshot struct {
	Committed *big.Int
	Recent    []Entry
}

type pendingEntry struct {
	entry Entry
	at    time.Time
	json  []byte
}

type Log struct {
	path            string
	now             func() time.Time
	requireExisting bool

	gate         chan struct{}
	observed     watermark
	hadLog       bool
	pending      []pendingEntry
	pendingBytes int
}

// Open does not create any files. A missing log is allowed for an explicit path
// when there is no evidence of lost spend.
func Open(path string) *Log {
	return &Log{path: filepath.Clean(path), now: time.Now, gate: make(chan struct{}, 1)}
}

// OpenExisting requires an initialized audit log and never creates it.
func OpenExisting(path string) *Log {
	l := Open(path)
	l.requireExisting = true
	return l
}

func (l *Log) acquire(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case l.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			l.release()
			return err
		}
		return nil
	}
}

func (l *Log) release() { <-l.gate }

// Read takes a snapshot without creating a log, lock or spend marker.
func (l *Log) Read(ctx context.Context) (Snapshot, error) {
	wait, cancel := context.WithTimeout(ctx, lockWait)
	err := l.acquire(wait)
	cancel()
	if err != nil {
		return Snapshot{}, err
	}
	defer l.release()

	h, _, err := l.load(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	l.addPending(h)
	if _, err := l.timeOnDay(ctx, h.cutoff); err != nil {
		return Snapshot{}, err
	}
	return h.snapshot(), nil
}

// Record keeps the exclusive lock from the read through durable publication.
// The caller must not release a signature unless Record returns nil.
func (l *Log) Record(ctx context.Context, decide func(committed *big.Int) (Entry, error)) error {
	wait, cancel := context.WithTimeout(ctx, lockWait)
	if err := l.acquire(wait); err != nil {
		cancel()
		return err
	}
	defer l.release()
	unlock, err := lockFile(wait, l.path+".lock")
	cancel()
	if err == nil {
		defer unlock()
	} else {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !errors.Is(err, os.ErrNotExist) || !missingParent(l.path) {
			return errLock
		}
	}

	h, mark, err := l.load(ctx)
	if err != nil {
		return err
	}
	l.addPending(h)
	// Flush old decisions as soon as the log is writable, even if the
	// queue has no room for another decision.
	if unlock != nil && len(l.pending) != 0 {
		if err := l.flush(ctx, h, mark); err != nil {
			return err
		}
		h, mark, err = l.load(ctx)
		if err != nil {
			return err
		}
	}
	if l.pendingBytes+maxEntryBytes > maxPendingBytes {
		return errPendingFull
	}
	if _, err := l.timeOnDay(ctx, h.cutoff); err != nil {
		return err
	}
	entry, err := decide(new(big.Int).Set(&h.committed))
	if err != nil {
		return err
	}
	at, err := l.timeOnDay(ctx, h.cutoff)
	if err != nil {
		return err
	}
	entry.Timestamp = at.Format(timestampForm)
	if _, ok := validEntry(entry); !ok {
		return errInvalidEntry
	}
	encoded, err := json.Marshal(entry)
	if err != nil || len(encoded)+len(entrySep) > maxEntryBytes {
		return errInvalidEntry
	}

	l.pending = append(l.pending, pendingEntry{entry: entry, at: at, json: encoded})
	l.pendingBytes += len(encoded) + len(entrySep)
	if unlock == nil {
		// Do not create a missing parent. Keep the decision in memory, but
		// withhold the signature as for any other failed write.
		return errWrite
	}
	h.add(entry, at)
	if err := l.flush(ctx, h, mark); err != nil {
		return err
	}
	_, err = l.timeOnDay(ctx, h.cutoff)
	return err
}

func (l *Log) load(ctx context.Context) (*history, watermark, error) {
	if err := ctx.Err(); err != nil {
		return nil, watermark{}, err
	}
	day := utcDay(l.now())
	// Read the marker first. A concurrent writer publishes the log before
	// the marker, so a read-only snapshot cannot see a new floor with an
	// older log unless the history itself was rolled back.
	mark, err := readWatermark(l.path)
	if err != nil {
		return nil, watermark{}, err
	}
	l.observe(mark.day, &mark.committed)
	l.hadLog = l.hadLog || !mark.day.IsZero()
	data, err := readFile(l.path, maxLogBytes)
	if err != nil {
		return nil, watermark{}, err
	}
	h, err := parse(ctx, data, day)
	if err != nil {
		return nil, watermark{}, err
	}
	if _, err := l.timeOnDay(ctx, day); err != nil {
		return nil, watermark{}, err
	}
	if err := l.observed.check(h); err != nil {
		return nil, watermark{}, err
	}
	if data == nil {
		if l.hadLog {
			return nil, watermark{}, errHistoryLost
		}
		if l.requireExisting {
			return nil, watermark{}, ErrUninitialized
		}
	}
	l.hadLog = l.hadLog || data != nil
	l.observe(day, &h.committed)
	return h, mark, nil
}

func (l *Log) addPending(h *history) {
	for _, e := range l.pending {
		h.add(e.entry, e.at)
	}
}

func (l *Log) flush(ctx context.Context, h *history, mark watermark) error {
	if _, err := l.timeOnDay(ctx, h.cutoff); err != nil {
		return err
	}
	if len(h.prefix)+l.pendingBytes+len(logEnd) > maxLogBytes {
		return errLogTooLarge
	}
	published, err := saveFile(l.path, h, l.pending)
	if !published {
		return errWrite
	}
	// A published log is visible even after a sync error. Do not count its
	// entries again as pending, or forget the new floor during this run.
	l.pending = nil
	l.pendingBytes = 0
	l.hadLog = true
	l.observe(h.cutoff, &h.committed)
	if err != nil {
		return errSync
	}
	return saveWatermark(l.path, mark, h.cutoff, &h.committed)
}

func utcDay(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}

func (l *Log) timeOnDay(ctx context.Context, day time.Time) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	now := l.now().UTC()
	if !utcDay(now).Equal(day) {
		return time.Time{}, errDayChanged
	}
	return now, nil
}

func missingParent(path string) bool {
	_, err := os.Stat(filepath.Dir(path))
	return errors.Is(err, os.ErrNotExist)
}
