package audit

import (
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestInitializeRequiredLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.json")
	l := OpenExisting(path)
	l.now = openTestLog(path).now
	if _, err := l.Read(t.Context()); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("Read returned %v for the uninitialized log", err)
	}
	checkNoDecision(t, l, ErrUninitialized)
	if err := Initialize(t.Context(), path, ""); err != nil {
		t.Fatal(err)
	}
	saved := path + ".saved"
	if err := os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}
	restarted := Open(path)
	restarted.now = l.now
	checkNoDecision(t, restarted, errHistoryLost)
	if err := Initialize(t.Context(), path, ""); err == nil {
		t.Fatal("Initialize reset a missing history with an existing spend marker")
	}
	if err := os.Rename(saved, path); err != nil {
		t.Fatal(err)
	}
	recordSpend(t, l, "0", "initialized", "10")
}

func TestInitializeCopiesValidLegacyBytesWithoutOverwrite(t *testing.T) {
	dir := t.TempDir()
	path, source := filepath.Join(dir, "new.json"), filepath.Join(dir, "legacy.json")
	const legacy = " [\n" + `{"timestamp":"2000-01-01T00:00:00.000Z","txHash":"legacy","decision":"signed","netOutflowLovelace":"1","assetMovements":0,"future":42}` + "\n]\n"
	if err := os.WriteFile(source, []byte(legacy[:len(legacy)-2]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(t.Context(), path, source); !errors.Is(err, errMalformed) {
		t.Fatalf("Initialize accepted corrupt legacy data: %v", err)
	}
	if err := os.WriteFile(source, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(t.Context(), path, source); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(t.Context(), path, ""); err == nil {
		t.Fatal("Initialize accepted an existing destination")
	}
	for _, file := range []string{path, source} {
		if data, err := os.ReadFile(file); err != nil || string(data) != legacy {
			t.Fatalf("Initialize changed legacy data: %q, %v", data, err)
		}
	}
}

func TestMigrationHonorsBothSpendMarkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		source, dest := filepath.Join(dir, "source.json"), filepath.Join(dir, "destination.json")
		if err := os.WriteFile(source, []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
		day := utcDay(time.Now())
		if err := saveWatermark(source, watermark{}, day, big.NewInt(10)); err != nil {
			t.Fatal(err)
		}
		if err := Initialize(t.Context(), dest, source); !errors.Is(err, errHistoryLost) {
			t.Fatalf("migration accepted a stale source: %v", err)
		}
		if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration published a stale source: %v", err)
		}

		// A restore can put the destination marker back between checking the
		// destination and publishing the first marker. Do not replace that file.
		if err := saveWatermark(dest, watermark{}, day, big.NewInt(10)); err != nil {
			t.Fatal(err)
		}
		if err := saveWatermark(dest, watermark{}, day, big.NewInt(3)); !errors.Is(err, errWatermarkWrite) {
			t.Fatalf("initial publication replaced an existing marker: %v", err)
		}
		mark, err := readWatermark(dest)
		if err != nil || mark.committed.String() != "10" {
			t.Fatalf("lost the restored spend floor: %v, %v", mark.committed.String(), err)
		}
	})
}
