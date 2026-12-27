package workspace

import (
	"errors"
	"os"
	"testing"
)

func TestCommitContextRestoresFileOnSaveFailure(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	fail := errors.New("database failed")
	save := func(string) error { return fail }
	path := m.ContextFile("chat")
	if err := m.CommitContext("chat", "first", save); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("failed init left a new context")
	}
	const original = "  original\r\n\r\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.CommitContext("chat", "new", save); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatal("previous context not restored exactly")
	}
	err := m.CommitContext("chat", "new", func(string) error {
		if e := os.WriteFile(path, []byte("manual"), 0600); e != nil {
			t.Fatal(e)
		}
		return fail
	})
	if !errors.Is(err, fail) || m.ReadContext("chat") != "manual" {
		t.Fatal("manual edit overwritten")
	}
}
