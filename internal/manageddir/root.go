// Package manageddir opens application-owned directories beneath the operator's
// configured data directory. Child paths must be ordinary directories, never links.
package manageddir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Open pins the final directory for rooted operations. The caller closes it.
func Open(base, target string, create bool) (*os.Root, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil || !filepath.IsLocal(rel) || base == "" || target == "" {
		return nil, errors.New("目录超出数据目录范围")
	}
	if create {
		if err := os.MkdirAll(base, 0700); err != nil {
			return nil, err
		}
	}
	r, err := os.OpenRoot(base)
	if err != nil || rel == "." {
		return r, err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		next, err := child(r, part, create)
		r.Close()
		if err != nil {
			return nil, err
		}
		r = next
	}
	return r, nil
}

func child(r *os.Root, name string, create bool) (*os.Root, error) {
	info, err := r.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := r.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = r.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeDir {
		return nil, errors.New("数据子目录不是普通目录")
	}
	next, err := r.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if pinned, err := next.Stat("."); err != nil || !os.SameFile(info, pinned) {
		next.Close()
		return nil, errors.New("数据子目录已变化")
	}
	return next, nil
}

func Ensure(base, target string) error {
	root, err := Open(base, target, true)
	if err != nil {
		return err
	}
	return root.Close()
}
