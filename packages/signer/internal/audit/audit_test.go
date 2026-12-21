package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func openTestLog(path string) *Log {
	l := Open(path)
	l.now = func() time.Time {
		return time.Date(2026, 1, 2, 2, 3, 4, 567890123, time.FixedZone("UTC+1", 3600))
	}
	return l
}

func TestLegacyHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	data := []byte(`[
  {"timestamp":"2026-01-01T23:59:59.999Z","txHash":"yesterday","decision":"signed","netOutflowLovelace":"500","assetMovements":0,"future":{"amount":18446744073709551617}},
  {"timestamp":"2026-01-02T00:00:00.000Z","txHash":"midnight","decision":"signed","netOutflowLovelace":"18446744073709551617","assetMovements":0},
  {"timestamp":"2026-01-02T00:00:00.001Z","txHash":"blocked","decision":"refused","netOutflowLovelace":"500","assetMovements":0,"reason":"over limit","rule":"fallback"},
  {"timestamp":"2026-01-02T00:00:00.002Z","txHash":"old-refusal","decision":"refused","netOutflowLovelace":"600","assetMovements":0},
  {"timestamp":"2026-01-02T00:00:00.003Z","txHash":"second","decision":"signed","netOutflowLovelace":"6","assetMovements":2}
]`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	l := openTestLog(path)
	s, err := l.Read(t.Context())
	if err != nil || s.Committed.String() != "18446744073709551623" {
		t.Fatalf("wrong total from legacy log: %v, %v", s.Committed, err)
	}
	for _, suffix := range []string{".lock", watermarkSuffix} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Read created an audit sidecar: %v", err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Read(t.Context()); !errors.Is(err, errHistoryLost) {
		t.Fatalf("Read forgot previously observed legacy spend: %v", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	err = l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
		if committed.String() != "18446744073709551623" {
			t.Fatalf("Record saw total %s", committed)
		}
		return Entry{Decision: "signed", TxHash: "new", NetOutflowLovelace: "8"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err = openTestLog(path).Read(t.Context())
	if err != nil || s.Committed.String() != "18446744073709551631" {
		t.Fatalf("wrong total after Record: %v, %v", s.Committed, err)
	}
	var hashes []string
	for _, e := range s.Recent {
		hashes = append(hashes, e.TxHash)
	}
	if got := strings.Join(hashes, ","); got != "new,second,old-refusal,blocked,midnight" {
		t.Fatalf("wrong recent order: %s", got)
	}
	if s.Recent[0].Timestamp != "2026-01-02T01:03:04.567Z" || s.Recent[3].Reason != "over limit" || s.Recent[3].Rule != "fallback" {
		t.Fatalf("wrong persisted audit details: %+v", s.Recent)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved []map[string]json.RawMessage
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 6 {
		t.Fatalf("did not retain the original entries: %d entries, %v", len(saved), err)
	}
	if got := string(saved[0]["future"]); got != `{"amount":18446744073709551617}` {
		t.Fatalf("unknown field not preserved: %q", got)
	}
	if saved[1]["reason"] != nil || saved[1]["rule"] != nil {
		t.Fatal("Record added optional fields to a legacy entry")
	}
}

func TestConcurrentRecordsUseOneDailyTotal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	const attempts = 8
	start := make(chan struct{})
	finished := make(chan error, attempts)
	for i := range attempts {
		l := openTestLog(path)
		go func() {
			<-start
			finished <- l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
				e := Entry{Decision: "refused", Reason: "daily limit", TxHash: strconv.Itoa(i), NetOutflowLovelace: "10"}
				if committed.Sign() == 0 {
					e.Decision, e.Reason = "signed", ""
				}
				return e, nil
			})
		}()
	}
	close(start)
	for range attempts {
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil || len(entries) != attempts {
		t.Fatalf("lost concurrent decisions: got %d entries, %v", len(entries), err)
	}
	var signed int
	for _, e := range entries {
		if e.Decision == "signed" {
			signed++
		}
	}
	if signed != 1 {
		t.Fatalf("got %d signatures with budget for one", signed)
	}
}

func TestCorruptHistoryIsNotReset(t *testing.T) {
	const signed = `{"timestamp":"2026-01-02T00:00:00.000Z","txHash":"one","decision":"signed","netOutflowLovelace":"10","assetMovements":0}`
	cases := map[string]string{
		"truncated JSON":     "[" + signed,
		"not an array":       "null",
		"invalid entry":      "[" + signed + ",null]",
		"negative amount":    strings.Replace("["+signed+"]", `"10"`, `"-10"`, 1),
		"ambiguous decision": "[" + strings.TrimSuffix(signed, "}") + `,"decision":"refused"}]`,
	}
	for name, contents := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.json")
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			l := openTestLog(path)
			if _, err := l.Read(t.Context()); err == nil {
				t.Error("Read accepted corrupt history")
			}
			called := false
			err := l.Record(t.Context(), func(*big.Int) (Entry, error) {
				called = true
				return Entry{Decision: "signed", TxHash: "two", NetOutflowLovelace: "10"}, nil
			})
			if err == nil || called {
				t.Fatal("Record authorized a decision with corrupt history")
			}
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, []byte(contents)) {
				t.Fatalf("Record replaced corrupt history: %q, %v", data, err)
			}
		})
	}
}

func TestMissingParentKeepsDecisionsUntilNextWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "audit.json")
	l := openTestLog(path)
	attempt := func(want string, e Entry) error {
		return l.Record(t.Context(), func(committed *big.Int) (Entry, error) {
			if committed.String() != want {
				t.Fatalf("decision saw total %s, want %s", committed, want)
			}
			return e, nil
		})
	}
	if err := attempt("0", Entry{Decision: "signed", TxHash: "withheld", NetOutflowLovelace: "10"}); err == nil {
		t.Fatal("Record succeeded despite missing parent")
	}
	if err := attempt("10", Entry{Decision: "refused", TxHash: "blocked", NetOutflowLovelace: "99", Reason: "over limit"}); err == nil {
		t.Fatal("Record succeeded despite missing parent")
	}
	s, err := l.Read(t.Context())
	if err != nil || s.Committed.String() != "10" || len(s.Recent) != 2 || s.Recent[0].Reason != "over limit" {
		t.Fatalf("wrong pending state: %+v, %v", s, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("audit operations must not create the parent: %v", err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := attempt("10", Entry{Decision: "signed", TxHash: "written", NetOutflowLovelace: "4"}); err != nil {
		t.Fatal(err)
	}
	s, err = openTestLog(path).Read(t.Context())
	if err != nil || s.Committed.String() != "14" || len(s.Recent) != 3 || s.Recent[1].Reason != "over limit" {
		t.Fatalf("wrong recovered state: %+v, %v", s, err)
	}
}
