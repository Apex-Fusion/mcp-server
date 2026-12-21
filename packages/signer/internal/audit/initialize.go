package audit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Initialize durably creates an audit log at a pristine path. An empty source
// selects a new log; otherwise it copies validated history without modifying
// the source. It never overwrites an existing destination or spend marker.
func Initialize(ctx context.Context, path, source string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path = filepath.Clean(path)
	data := []byte("[]\n")
	var sourceInfo os.FileInfo
	if source != "" {
		var err error
		data, sourceInfo, err = readSource(source)
		if err != nil {
			return fmt.Errorf("cannot read source audit log: %w", err)
		}
	}
	day := utcDay(time.Now())
	h, err := parse(ctx, data, day)
	if err != nil {
		return fmt.Errorf("cannot import source audit log: %w", err)
	}
	if source != "" {
		// Unmarked 3.0.x backups are valid. When a newer backup includes
		// a spend floor, migration must enforce it just like a live reader.
		mark, err := readWatermark(source)
		if err != nil {
			return err
		}
		if err := mark.check(h); err != nil {
			return err
		}
	}

	wait, cancel := context.WithTimeout(ctx, lockWait)
	unlock, err := lockFile(wait, path+".lock")
	cancel()
	if err != nil {
		return fmt.Errorf("cannot lock audit log for initialization: %w", err)
	}
	defer unlock()

	for _, name := range [...]string{path, path + watermarkSuffix} {
		if _, err := os.Lstat(name); err == nil {
			return errors.New("audit log or its spend marker already exists")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	temp := path + tempSuffix
	if sourceInfo != nil {
		if info, err := os.Lstat(temp); err == nil && os.SameFile(info, sourceInfo) {
			return errors.New("source audit log is in the destination's reserved temporary slot")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !utcDay(time.Now()).Equal(day) {
		return errDayChanged
	}
	_, err = publishFile(path, temp, false, func(w *bufio.Writer) error {
		_, err := w.Write(data)
		return err
	})
	if err != nil {
		return fmt.Errorf("cannot publish audit log: %w", err)
	}
	return saveWatermark(path, watermark{}, day, &h.committed)
}

func readSource(source string) ([]byte, os.FileInfo, error) {
	f, err := openRegular(source, false)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := readBytes(f, maxLogBytes)
	return data, info, err
}
