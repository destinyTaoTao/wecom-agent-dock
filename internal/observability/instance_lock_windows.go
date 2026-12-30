//go:build windows

package observability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

// InstanceLock holds an OS-enforced exclusive lock on <data_dir>/wecom-agent-dock.lock
// so launching a second bot instance fails fast instead of kicking off the live
// WeCom WebSocket connection. The OS automatically releases the lock on crash.
type InstanceLock struct {
	file *os.File
	path string
}

func AcquireInstanceLock(lockPath string) (*InstanceLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	ol := new(windows.Overlapped)
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, ol,
	)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("检测到另一个 wecom-agent-dock 实例正在运行（锁文件：%s），请先停止旧实例避免顶掉企微长连接", lockPath)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	_ = f.Sync()
	return &InstanceLock{file: f, path: lockPath}, nil
}

func (l *InstanceLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, ol)
	_ = l.file.Close()
	l.file = nil
}

// InspectInstanceLock performs a zero-side-effect, non-blocking probe to report
// whether lockPath is currently held by a running instance. It never creates
// directories or files, never modifies file contents, and never deletes lockPath.
func InspectInstanceLock(lockPath string) bool {
	if strings.TrimSpace(lockPath) == "" {
		return false
	}
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		_ = f.Close()
		return false
	}
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, ol,
	); err != nil {
		_ = f.Close()
		return true
	}
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
	_ = f.Close()
	return false
}
