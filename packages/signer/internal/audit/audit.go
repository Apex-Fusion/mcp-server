package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	maxLogBytes   = 32 << 20
	maxEntryBytes = 64 << 10
	timestampForm = "2006-01-02T15:04:05.000Z"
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
)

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
	path string
	now  func() time.Time

	mu           sync.Mutex
	pending      []pendingEntry
	pendingBytes int
}

// Open does not create the log, its directory, or the lock file.
func Open(path string) *Log {
	return &Log{path: filepath.Clean(path), now: time.Now}
}

// Read takes a read-only snapshot. A concurrent replacement leaves an open
// reader with a complete file. Only Record can authorize and record a spend.
func (l *Log) Read() (Snapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := readFile(l.path)
	if err != nil {
		return Snapshot{}, err
	}
	h, err := l.parse(data, l.now().UTC())
	if err != nil {
		return Snapshot{}, err
	}
	return h.snapshot(), nil
}

// Record keeps the lock from the read through the durable replacement. The
// caller must not release a signature unless Record returns nil.
func (l *Log) Record(decide func(committed *big.Int) (Entry, error)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pendingBytes+maxEntryBytes > maxLogBytes {
		return errPendingFull
	}

	var data []byte
	unlock, err := lockFile(l.path + ".lock")
	if err == nil {
		defer unlock()
		data, err = readFile(l.path)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) || !missingParent(l.path) {
		return errLock
	}
	// A missing directory cannot hold a log. Still make the decision for
	// this attempt, but keep its record in memory and return a write error.

	now := l.now().UTC()
	h, err := l.parse(data, now)
	if err != nil {
		return err
	}
	entry, err := decide(&h.committed)
	if err != nil {
		return err
	}
	// Use the same day for the spend check and the decision timestamp.
	entry.Timestamp = now.Format(timestampForm)
	if _, ok := validEntry(entry); !ok {
		return errInvalidEntry
	}
	encoded, err := json.Marshal(entry)
	const separatorBytes = len(",\n  ")
	if err != nil || len(encoded)+separatorBytes > maxEntryBytes {
		return errInvalidEntry
	}
	l.pending = append(l.pending, pendingEntry{entry: entry, at: now, json: encoded})
	l.pendingBytes += len(encoded) + separatorBytes
	if unlock == nil {
		return errWrite
	}
	if len(h.prefix)+l.pendingBytes+len("\n]\n") > maxLogBytes {
		return errLogTooLarge
	}
	published, err := saveFile(l.path, h, l.pending)
	if published {
		// Even if syncing the directory fails, the new file is visible to
		// the next read. Do not count its entries twice in this process.
		l.pending = nil
		l.pendingBytes = 0
		if err != nil {
			return errSync
		}
	} else if err != nil {
		return errWrite
	}
	return nil
}

func missingParent(path string) bool {
	_, err := os.Stat(filepath.Dir(path))
	return errors.Is(err, os.ErrNotExist)
}

func readFile(path string) ([]byte, error) {
	f, err := openRegular(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errRead
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLogBytes+1))
	if err != nil {
		return nil, errRead
	}
	if len(data) > maxLogBytes {
		return nil, errLogTooLarge
	}
	return data, nil
}

func saveFile(path string, h *history, pending []pendingEntry) (published bool, err error) {
	f, err := privateTemp(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	name := f.Name()
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if !published {
			_ = os.Remove(name)
		}
	}()

	w := bufio.NewWriter(f)
	if _, err := w.Write(h.prefix); err != nil {
		return false, err
	}
	sep := ",\n  "
	if !h.hasDiskEntries {
		sep = "\n  "
	}
	for _, e := range pending {
		if _, err := w.WriteString(sep); err != nil {
			return false, err
		}
		if _, err := w.Write(e.json); err != nil {
			return false, err
		}
		sep = ",\n  "
	}
	if _, err := w.WriteString("\n]\n"); err != nil {
		return false, err
	}
	if err := w.Flush(); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	err = f.Close()
	f = nil
	if err != nil {
		return false, err
	}
	return replaceFile(name, path)
}
