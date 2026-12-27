package workspace

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOpaqueRoomAndMessageNames(t *testing.T) {
	used := map[string]bool{}
	for _, id := range []string{"wrRoom", "wrroom", "WrRoom", "wrroom.", " wrroom", "..", "NUL", "COM1", "dir/child", "dir:child", strings.Repeat("x", 200)} {
		name := SafeChatDirName(id)
		key := strings.ToLower(name)
		if used[key] || name != SafeChatDirName(id) || !filepath.IsLocal(name) || filepath.Base(name) != name || len(name) > 50 || strings.TrimRight(name, " .") != name {
			t.Errorf("unsafe/colliding path for %q: %s", id, name)
		}
		used[key] = true
	}
}
