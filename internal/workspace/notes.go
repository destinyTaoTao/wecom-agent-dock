package workspace

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
)

const maxNoteBytes = 4 << 20

func (m *Manager) readNote(file string) ([]byte, error) {
	dir, err := manageddir.Open(m.dataDir, filepath.Dir(file), false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readNote(dir, filepath.Base(file))
}

func readNote(dir *os.Root, name string) ([]byte, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("群笔记不是普通文件")
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if pinned, err := f.Stat(); err != nil || !os.SameFile(info, pinned) {
		return nil, errors.New("群笔记已变化")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxNoteBytes+1))
	if len(data) > maxNoteBytes {
		return nil, fmt.Errorf("%s 超过 4 MiB 上限", name)
	}
	return data, err
}

func writeNewFile(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return errors.Join(err, dir.Remove(name))
	}
	return nil
}

func replaceNote(dir *os.Root, name string, data []byte) error {
	if len(data) > maxNoteBytes {
		return fmt.Errorf("%s 超过 4 MiB 上限", name)
	}
	return replaceFile(dir, name, data)
}

func replaceFile(dir *os.Root, name string, data []byte) error {
	tmp := ".tmp-" + rand.Text()
	if err := writeNewFile(dir, tmp, data); err != nil {
		return err
	}
	if err := dir.Rename(tmp, name); err != nil {
		return errors.Join(err, dir.Remove(tmp))
	}
	return nil
}
