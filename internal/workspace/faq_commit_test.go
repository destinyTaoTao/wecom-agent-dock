package workspace

import (
	"errors"
	"os"
	"testing"
)

func TestFAQCommitRestoresPriorFileAndPreservesManualChanges(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	if _, err := m.AppendFAQ("g", "question", "confirmed", "admin"); err != nil {
		t.Fatal(err)
	}
	path := m.FAQFile("g")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("store unavailable")
	for _, entry := range []*FAQEntry{{Question: "q2", Conclusion: "second"}, nil} {
		if err := m.CommitFAQ("g", entry, func(string) error { return fail }); !errors.Is(err, fail) {
			t.Fatal(err)
		}
		after, e := os.ReadFile(path)
		if e != nil || string(before) != string(after) {
			t.Fatal("file was not restored exactly")
		}
	}
	err = m.CommitFAQ("g", nil, func(string) error {
		if e := os.WriteFile(path, []byte("manual"), 0600); e != nil {
			t.Fatal(e)
		}
		return fail
	})
	if !errors.Is(err, fail) || m.ReadFAQ("g") != "manual" {
		t.Fatal("manual edit was lost")
	}
}
