package audit

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func recordSpend(t *testing.T, l *Log, want, hash, amount string) {
	t.Helper()
	if err := l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
		if committed.String() != want {
			t.Errorf("decision saw total %s, want %s", committed, want)
		}
		return Entry{Decision: "signed", TxHash: hash, NetOutflowLovelace: amount}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkNoDecision(t *testing.T, l *Log, want error) {
	t.Helper()
	err := l.Record(t.Context(), func(*big.Int) (Entry, error) {
		t.Error("Record reached the decision with unavailable history")
		return Entry{}, nil
	})
	if !errors.Is(err, want) {
		t.Fatalf("Record returned %v, want %v", err, want)
	}
}

func TestHistoryLossAndRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.json")
	writer, reader := openTestLog(path), openTestLog(path)
	recordSpend(t, writer, "0", "one", "3")
	stale, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSpend(t, writer, "3", "two", "7")
	s, err := reader.Read(t.Context())
	if err != nil || s.Committed.String() != "10" {
		t.Fatalf("wrong snapshot before archive: %+v, %v", s, err)
	}
	archive := filepath.Join(dir, "audit.saved.json")
	if err := os.Rename(path, archive); err != nil {
		t.Fatal(err)
	}
	for _, replacement := range [][]byte{nil, stale} {
		if replacement != nil {
			if err := os.WriteFile(path, replacement, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := reader.Read(t.Context()); !errors.Is(err, errHistoryLost) {
			t.Fatalf("live Read accepted missing or stale history: %v", err)
		}
		checkNoDecision(t, writer, errHistoryLost)
		checkNoDecision(t, openTestLog(path), errHistoryLost)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(archive, path); err != nil {
		t.Fatal(err)
	}
	recordSpend(t, openTestLog(path), "10", "restored", "1")
	if err := os.Rename(path, archive); err != nil {
		t.Fatal(err)
	}
	tomorrow := writer.now().AddDate(0, 0, 1)
	writer.now = func() time.Time { return tomorrow }
	checkNoDecision(t, writer, errHistoryLost)
	if err := os.WriteFile(path, []byte("[]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	recordSpend(t, writer, "0", "after-archive", "2")
}

func TestPublishedLogStillWithholdsOnMarkerFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	l := openTestLog(path)
	err := l.Record(t.Context(), func(*big.Int) (Entry, error) {
		// Make the marker destination unavailable after the history read.
		if err := os.Mkdir(path+watermarkSuffix, 0700); err != nil {
			return Entry{}, err
		}
		return Entry{Decision: "signed", TxHash: "withheld", NetOutflowLovelace: "10"}, nil
	})
	if !errors.Is(err, errWatermarkWrite) {
		t.Fatalf("Record returned %v after failed marker publication", err)
	}
	if err := os.Remove(path + watermarkSuffix); err != nil {
		t.Fatal(err)
	}
	saved := path + ".saved"
	if err := os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}
	checkNoDecision(t, l, errHistoryLost)
	if err := os.Rename(saved, path); err != nil {
		t.Fatal(err)
	}
	recordSpend(t, l, "10", "restored", "1")
}

func TestUTCDayChangeWithholdsDecision(t *testing.T) {
	for _, stage := range []string{"read", "decision"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.json")
			l := Open(path)
			before := time.Date(2026, 1, 2, 23, 59, 59, 999000000, time.UTC)
			now := before
			l.now = func() time.Time { return now }
			recordSpend(t, l, "0", "previous-day", "10")

			after := before.Add(time.Millisecond)
			called := false
			if stage == "read" {
				l.now = func() time.Time {
					sample := now
					now = after
					return sample
				}
			}
			err := l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
				called = true
				if committed.String() != "10" {
					t.Errorf("decision saw total %s before rollover, want 10", committed)
				}
				now = after
				return Entry{Decision: "signed", TxHash: "withheld", NetOutflowLovelace: "20"}, nil
			})
			if !errors.Is(err, errDayChanged) || called != (stage == "decision") {
				t.Fatalf("Record during UTC rollover: called=%v, err=%v", called, err)
			}
			recordSpend(t, l, "0", "new-day", "2")
			s, err := l.Read(t.Context())
			if err != nil || s.Committed.String() != "2" || len(s.Recent) != 2 ||
				s.Recent[0].Timestamp != "2026-01-03T00:00:00.000Z" {
				t.Fatalf("wrong history after rollover: %+v, %v", s, err)
			}
		})
	}
}

func TestAuditLockWaitHonorsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	holder, contender := openTestLog(path), openTestLog(path)
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var holderErr error
	go func() {
		defer close(finished)
		holderErr = holder.Record(t.Context(), func(*big.Int) (Entry, error) {
			close(started)
			<-release
			return Entry{Decision: "signed", TxHash: "holder", NetOutflowLovelace: "10"}, nil
		})
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-finished
	})
	select {
	case <-started:
	case <-finished:
		t.Fatalf("holder did not lock the log: %v", holderErr)
	}

	wait := func(ctx context.Context, l *Log) error {
		return l.Record(ctx, func(*big.Int) (Entry, error) {
			return Entry{}, errors.New("canceled Record reached the decision")
		})
	}
	for name, blocked := range map[string]func(context.Context) error{
		"Record, same instance":  func(ctx context.Context) error { return wait(ctx, holder) },
		"Record, other instance": func(ctx context.Context) error { return wait(ctx, contender) },
		"Read, same instance":    func(ctx context.Context) error { _, err := holder.Read(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer cancel()
			outcome := make(chan error, 1)
			go func() { outcome <- blocked(ctx) }()
			select {
			case err := <-outcome:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("locked request returned %v, want a deadline error", err)
				}
			case <-time.After(time.Second):
				t.Fatal("locked request did not honor the deadline")
			}
		})
	}
	close(release)
	<-finished
	if holderErr != nil {
		t.Fatal(holderErr)
	}
	recordSpend(t, contender, "10", "after-release", "2")
}

func TestFullPendingQueueRecovers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "audit.json")
	l := openTestLog(path)
	attempt := func(e Entry) error {
		return l.Record(t.Context(), func(*big.Int) (Entry, error) { return e, nil })
	}
	if err := attempt(Entry{Decision: "signed", TxHash: "withheld", NetOutflowLovelace: "10"}); !errors.Is(err, errWrite) {
		t.Fatalf("missing parent: %v", err)
	}
	refusal := Entry{Decision: "refused", NetOutflowLovelace: "99", Reason: strings.Repeat("x", maxEntryBytes-256)}
	last := ""
	full := false
	for i := range maxPendingBytes/(maxEntryBytes-256) + 2 {
		refusal.TxHash = strconv.Itoa(i)
		err := attempt(refusal)
		if errors.Is(err, errPendingFull) {
			full = true
			break
		}
		if !errors.Is(err, errWrite) {
			t.Fatalf("queued refusal: %v", err)
		}
		last = refusal.TxHash
	}
	if !full {
		t.Fatal("the missing parent did not fill the queue")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	err := l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
		s, err := openTestLog(path).Read(t.Context())
		if err != nil || s.Committed.String() != "10" || len(s.Recent) == 0 ||
			s.Recent[0].TxHash != last || committed.String() != "10" {
			t.Errorf("backlog was not flushed before the decision: committed=%s, disk=%v, err=%v", committed, s.Committed, err)
		}
		return Entry{Decision: "signed", TxHash: "after-flush", NetOutflowLovelace: "2"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := openTestLog(path).Read(t.Context())
	if err != nil || s.Committed.String() != "12" {
		t.Fatalf("wrong total after flushing pending decisions: %v, %v", s.Committed, err)
	}
}

func TestInterruptedReplacementOnlyCleansOwnTemp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	own := path + tempSuffix
	other := path + ".other" + tempSuffix
	for _, file := range []string{own, other} {
		if err := os.WriteFile(file, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	l := openTestLog(path)
	if _, err := l.Read(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Fatalf("Read removed the interrupted write: %v", err)
	}
	recordSpend(t, l, "0", "new", "1")
	if _, err := os.Stat(own); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Record left its temporary file: %v", err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "partial" {
		t.Fatalf("Record changed another log's temporary file: %q, %v", data, err)
	}
}
