package workspace

import (
	"errors"
	"os"
	"strings"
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

func TestDeleteFAQCompensatesAndPreservesOtherMarkdown(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	for _, body := range []string{"first\n## nested\ntext", "second\n## [2024-12-19 12:00] (pinned by someone)\nquoted answer", "third"} {
		if _, err := m.AppendFAQ("g", "", body, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	original := m.ReadFAQ("g")
	if CountFAQ(original) != 3 || strings.Join(FAQSummaries(original), ",") != "first,second,third" {
		t.Fatal(original)
	}
	for _, number := range []int{0, 4} {
		if err := m.DeleteFAQ("g", number, func(string) error { t.Fatal("unexpected commit"); return nil }); !errors.Is(err, ErrFAQNumber) {
			t.Fatal(err)
		}
	}
	fail := errors.New("database unavailable")
	if err := m.DeleteFAQ("g", 2, func(string) error { return fail }); !errors.Is(err, fail) || m.ReadFAQ("g") != original {
		t.Fatal("FAQ rollback failed", err)
	}
	if err := m.DeleteFAQ("g", 2, func(hash string) error {
		if hash != m.ContextHash("g") {
			t.Fatal("stale hash")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after := m.ReadFAQ("g")
	if !strings.Contains(after, "first\n## nested\ntext") || !strings.HasSuffix(after, "third") || strings.Contains(after, "quoted answer") || CountFAQ(after) != 2 {
		t.Fatal(after)
	}
}
