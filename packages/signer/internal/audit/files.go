package audit

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"time"
)

const (
	tempSuffix = ".signer-audit.tmp"
	entrySep   = ",\n  "
	logEnd     = "\n]\n"
)

func lockFile(ctx context.Context, path string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openRegular(path, true)
	if err != nil {
		return nil, err
	}
	var retry *time.Ticker
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		unlock, err := tryFileLock(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if unlock != nil {
			if err := ctx.Err(); err != nil {
				unlock()
				return nil, err
			}
			return unlock, nil
		}
		if retry == nil {
			retry = time.NewTicker(10 * time.Millisecond)
			defer retry.Stop()
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-retry.C:
		}
	}
}

func readFile(path string, limit int) ([]byte, error) {
	f, err := openRegular(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errRead
	}
	defer f.Close()
	return readBytes(f, limit)
}

func readBytes(f *os.File, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, errRead
	}
	if len(data) > limit {
		return nil, errLogTooLarge
	}
	return data, nil
}

func saveFile(path string, h *history, pending []pendingEntry) (bool, error) {
	return publishFile(path, path+tempSuffix, true, func(w *bufio.Writer) error {
		if _, err := w.Write(h.prefix); err != nil {
			return err
		}
		sep := entrySep
		if !h.hasDiskEntries {
			sep = "\n  "
		}
		for _, e := range pending {
			if _, err := w.WriteString(sep); err != nil {
				return err
			}
			if _, err := w.Write(e.json); err != nil {
				return err
			}
			sep = entrySep
		}
		_, err := w.WriteString(logEnd)
		return err
	})
}

// publishFile requires the destination log's exclusive lock. The log and its
// watermark use the same private temporary slot, one replacement at a time.
func publishFile(path, temp string, overwrite bool, write func(*bufio.Writer) error) (published bool, err error) {
	f, err := privateTemp(temp)
	if errors.Is(err, os.ErrExist) {
		// Only remove the reserved regular file for this log. Never scan
		// for temporary files or remove a directory or symlink here.
		if info, err := os.Lstat(temp); err != nil {
			return false, err
		} else if !info.Mode().IsRegular() {
			return false, errNotRegular
		}
		if err := os.Remove(temp); err != nil {
			return false, err
		}
		f, err = privateTemp(temp)
	}
	if err != nil {
		return false, err
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if !published {
			_ = os.Remove(temp)
		}
	}()

	w := bufio.NewWriter(f)
	if err := write(w); err != nil {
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
	return replaceFile(temp, path, overwrite)
}
