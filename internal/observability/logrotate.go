package observability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// RotatingFileWriter is a zero-dependency thread-safe file writer that rotates
// `<path>` -> `<path>.1`, `.2`, ... once size exceeds maxBytes.
type RotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	curSize    int64
}

func NewRotatingFileWriter(path string, maxSizeMB, maxBackups int) (*RotatingFileWriter, error) {
	if maxSizeMB <= 0 {
		maxSizeMB = 10
	}
	if maxBackups <= 0 {
		maxBackups = 3
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	w := &RotatingFileWriter{
		path:       path,
		maxBytes:   int64(maxSizeMB) * 1024 * 1024,
		maxBackups: maxBackups,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.curSize = info.Size()
	return nil
}

func (w *RotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.curSize+int64(len(p)) > w.maxBytes && w.curSize > 0 {
		if err := w.rotateLocked(); err != nil && w.file == nil {
			return 0, err
		}
	}
	if w.file == nil {
		return 0, errors.New("observability: log file handle unavailable")
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	return n, err
}

func (w *RotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
		w.curSize = 0
	}
	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)
	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		_ = os.Rename(src, dst)
	}
	renameErr := os.Rename(w.path, w.path+".1")
	if err := w.openLocked(); err != nil {
		// If rotating moved the current file aside but opening a fresh file failed,
		// attempt to move the backup back and reopen so logging can recover cleanly.
		if renameErr == nil {
			_ = os.Rename(w.path+".1", w.path)
			if reopenErr := w.openLocked(); reopenErr == nil {
				return fmt.Errorf("rotate log %q: %w", w.path, err)
			}
		}
		return fmt.Errorf("rotate log %q: %w", w.path, err)
	}
	if renameErr != nil {
		return fmt.Errorf("rotate log %q: %w", w.path, renameErr)
	}
	return nil
}

func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	w.curSize = 0
	return err
}
