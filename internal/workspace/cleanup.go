package workspace

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
)

var privateID = regexp.MustCompile("^[a-f0-9]{32}$")
var managedID = regexp.MustCompile("^id-[a-zA-Z0-9_-]{0,16}-[a-f0-9]{24}$")

// Personal skill troubleshooting journals accumulate low-frequency empirical
// lessons across sessions and must not be reaped by the 14-day CLI session cleanup.
const skillJournalRetention = 180 * 24 * time.Hour

// A symlink can point to an unrelated subtree even when its name looks
// correct. Pin each parent and delete only direct children of that parent.
func (m *Manager) cleanupRooms(area, sub string, maxAge time.Duration, skip func(string) bool) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	base := filepath.Join(m.dataDir, area)
	root, err := manageddir.Open(m.dataDir, base, false)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	parents, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	now := time.Now()
	cutoff := now.Add(-maxAge)
	var removed int
	var firstErr error
	for _, p := range parents {
		if p.Type() != os.ModeDir || (area == "groups" && !managedID.MatchString(p.Name())) {
			continue
		}
		parentCutoff := cutoff
		if area == "private" && p.Name() == "skill-journals" && maxAge < skillJournalRetention {
			parentCutoff = now.Add(-skillJournalRetention)
		}
		path := filepath.Join(base, p.Name(), sub)
		parent, err := manageddir.Open(m.dataDir, path, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			var n int
			n, err = removeExpired(parent, path, area == "private", parentCutoff, skip)
			parent.Close()
			removed += n
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return removed, firstErr
}

func removeExpired(parent *os.Root, path string, private bool, cutoff time.Time, skip func(string) bool) (int, error) {
	entries, err := fs.ReadDir(parent.FS(), ".")
	if err != nil {
		return 0, err
	}
	pattern := managedID
	if private {
		pattern = privateID
	}
	removed := 0
	var firstErr error
	for _, e := range entries {
		name := e.Name()
		if e.Type() != os.ModeDir || !pattern.MatchString(name) || (skip != nil && skip(filepath.Join(path, name))) {
			continue
		}
		info, err := parent.Lstat(name)
		if err != nil || info.Mode().Type() != os.ModeDir || !info.ModTime().Before(cutoff) {
			continue
		}
		if private {
			home, err := parent.OpenRoot(name)
			if err != nil {
				continue
			}
			ok := inactiveHome(home, cutoff)
			home.Close()
			if !ok {
				continue
			}
		}
		current, err := parent.Lstat(name)
		if err != nil || !os.SameFile(info, current) || !current.ModTime().Before(cutoff) {
			continue
		}
		if err := parent.RemoveAll(name); err == nil {
			removed++
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return removed, firstErr
}

// Treat unreadable and unusually large trees as active. Never follow login
// or skill links when estimating the last activity of a private CLI home.
func inactiveHome(root *os.Root, cutoff time.Time) bool {
	const maxEntries = 4096
	visited := 0
	var walk func(string, int) bool
	walk = func(dir string, depth int) bool {
		f, err := root.Open(dir)
		if err != nil {
			return false
		}
		defer f.Close()
		for {
			items, err := f.ReadDir(128)
			if err != nil && !errors.Is(err, io.EOF) {
				return false
			}
			for _, entry := range items {
				visited++
				if visited > maxEntries {
					return false
				}
				if entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				child := filepath.Join(dir, entry.Name())
				info, err := root.Lstat(child)
				if err != nil || !info.ModTime().Before(cutoff) {
					return false
				}
				if info.Mode().Type() == os.ModeDir && (depth >= 8 || !walk(child, depth+1)) {
					return false
				}
			}
			if errors.Is(err, io.EOF) {
				return true
			}
		}
	}
	return walk(".", 0)
}
