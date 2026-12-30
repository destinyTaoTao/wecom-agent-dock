package observability

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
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
	closed     bool
	expired    string // only the oldest file of a successfully committed rotation
	curSize    int64
	retryAfter time.Time
	nowFunc    func() time.Time
	renameFunc func(oldpath, newpath string) error
	removeFunc func(string) error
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
		removeFunc: os.Remove,
	}
	// A previous process may have stopped after moving the active file.
	// Only restore into a missing path. If both exist, neither may be discarded.
	stage := path + ".rotating"
	if st, err := os.Lstat(stage); err == nil && st.Mode().IsRegular() {
		if err := w.rename(stage, path); err != nil {
			fmt.Fprintln(os.Stderr, "[WARN] 发现未完成的日志轮转，已保留原暂存文件，请核对备份。")
		}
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
	// Never overwrite a backup left in place by a failed move or rollback.
	if _, err := os.Lstat(newpath); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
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
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	full := w.curSize > 0 && w.curSize+int64(len(p)) > w.maxBytes
	if (full || w.expired != "") && !w.now().Before(w.retryAfter) {
		// Never retire another backup while a previous removal is blocked.
		err := w.removeExpiredLocked()
		if err == nil && full {
			err = w.rotateLocked()
		}
		if err != nil {
			w.retryAfter = w.now().Add(rotateRetryCooldown)
			// slog itself writes here. Report once per attempt without recursion,
			// paths or OS error text. A successful fallback append still succeeds.
			fmt.Fprintln(os.Stderr, "[WARN] 日志轮转失败，请检查文件占用、磁盘空间及暂存备份。")
			if w.file == nil {
				return 0, err
			}
		}
	}
	if w.file == nil {
		return 0, errors.New("observability: log file handle unavailable")
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	return n, err
}

func (w *RotatingFileWriter) removeExpiredLocked() error {
	if w.expired == "" {
		return nil
	}
	if err := w.removeFunc(w.expired); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	w.expired = ""
	return nil
}

func (w *RotatingFileWriter) rotateLocked() error {
	// Record every successful move, including the oldest backup. Until a new
	// active handle has opened, the entire rotation must be reversible.
	type move struct{ from, to string }
	var moved []move
	shift := func(from, to string) error {
		if err := w.rename(from, to); err != nil {
			return err
		}
		moved = append(moved, move{from, to})
		return nil
	}
	rollback := func(cause error) error {
		for i := len(moved) - 1; i >= 0; i-- {
			if err := w.rename(moved[i].to, moved[i].from); err != nil {
				cause = errors.Join(cause, err)
			}
		}
		return errors.Join(cause, w.openLocked())
	}

	closeErr := w.file.Close()
	w.file = nil
	w.curSize = 0
	if closeErr != nil {
		return rollback(closeErr)
	}
	stage := w.path + ".rotating"
	if _, err := os.Lstat(stage); err == nil {
		stage += "." + rand.Text()
	}
	if err := shift(w.path, stage); err != nil {
		return rollback(err)
	}
	var expired string
	for i := w.maxBackups; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		st, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return rollback(err)
		}
		if !st.Mode().IsRegular() {
			return rollback(errors.New("observability: invalid log backup"))
		}
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if i == w.maxBackups {
			expired = stage + ".oldest." + rand.Text()
			dst = expired
		}
		if err := shift(src, dst); err != nil {
			return rollback(err)
		}
	}
	if err := shift(stage, w.path+".1"); err != nil {
		return rollback(err)
	}
	if err := w.openLocked(); err != nil {
		return rollback(err)
	}
	w.retryAfter = time.Time{}
	w.expired = expired
	return w.removeExpiredLocked()
}

func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	err := w.removeExpiredLocked()
	if w.file == nil {
		return err
	}
	err = errors.Join(err, w.file.Close())
	w.file = nil
	w.curSize = 0
	return err
}

type redactingWriter struct {
	mu     sync.Mutex
	dst    io.Writer
	redact func(string) string
}

// NewRedactingWriter wraps dst with a thread-safe credential redaction filter
// on each written log record or block while preserving io.Writer byte-count
// semantics when composed inside io.MultiWriter.
func NewRedactingWriter(dst io.Writer, redact func(string) string) io.Writer {
	if dst == nil {
		dst = io.Discard
	}
	return &redactingWriter{
		dst:    dst,
		redact: redact,
	}
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	out := p
	if w.redact != nil {
		out = []byte(w.redact(string(p)))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.dst.Write(out)
	if err != nil {
		return 0, err
	}
	if n != len(out) {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}
