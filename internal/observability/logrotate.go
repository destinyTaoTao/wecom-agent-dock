package observability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const rotateRetryCooldown = 30 * time.Second

// RotatingFileWriter is a zero-dependency thread-safe file writer that rotates
// `<path>` -> `<path>.1`, `.2`, ... once size exceeds maxBytes.
type RotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	curSize    int64
	retryAfter time.Time
	nowFunc    func() time.Time
	renameFunc func(oldpath, newpath string) error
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

func (w *RotatingFileWriter) now() time.Time {
	if w.nowFunc != nil {
		return w.nowFunc()
	}
	return time.Now()
}

func (w *RotatingFileWriter) rename(oldpath, newpath string) error {
	if w.renameFunc != nil {
		return w.renameFunc(oldpath, newpath)
	}
	return os.Rename(oldpath, newpath)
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
	if w.curSize+int64(len(p)) > w.maxBytes && w.curSize > 0 && !w.now().Before(w.retryAfter) {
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
	// Move the active log file aside first so locked-file rename failures on Windows
	// never delete or shift existing .1/.2/... backups.
	staging := w.path + ".rotating"
	if st, err := os.Lstat(staging); err == nil && st.Mode().IsRegular() {
		_ = os.Remove(staging)
	}
	if renameErr := w.rename(w.path, staging); renameErr != nil {
		w.retryAfter = w.now().Add(rotateRetryCooldown)
		if openErr := w.openLocked(); openErr != nil {
			return fmt.Errorf("rotate log %q: %w", w.path, openErr)
		}
		return fmt.Errorf("rotate log %q: %w", w.path, renameErr)
	}

	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)
	shiftedFrom := make([]int, 0, w.maxBackups)
	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if err := w.rename(src, dst); err == nil {
			shiftedFrom = append(shiftedFrom, i)
		}
	}
	if promoteErr := w.rename(staging, w.path+".1"); promoteErr != nil {
		// Restore backups in reverse order and move staging back to the active log path.
		for j := len(shiftedFrom) - 1; j >= 0; j-- {
			i := shiftedFrom[j]
			_ = w.rename(fmt.Sprintf("%s.%d", w.path, i+1), fmt.Sprintf("%s.%d", w.path, i))
		}
		_ = w.rename(staging, w.path)
		w.retryAfter = w.now().Add(rotateRetryCooldown)
		if openErr := w.openLocked(); openErr != nil {
			return fmt.Errorf("rotate log %q: %w", w.path, openErr)
		}
		return fmt.Errorf("rotate log %q: %w", w.path, promoteErr)
	}

	if err := w.openLocked(); err != nil {
		// If opening a fresh file failed, move .1 back so logging can recover cleanly.
		_ = w.rename(w.path+".1", w.path)
		w.retryAfter = w.now().Add(rotateRetryCooldown)
		if reopenErr := w.openLocked(); reopenErr == nil {
			return fmt.Errorf("rotate log %q: %w", w.path, err)
		}
		return fmt.Errorf("rotate log %q: %w", w.path, err)
	}
	w.retryAfter = time.Time{}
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
