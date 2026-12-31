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
		if _, err := m.CommitFAQ("g", entry, func(string) error { return fail }); !errors.Is(err, fail) {
			t.Fatal(err)
		}
		after, e := os.ReadFile(path)
		if e != nil || string(before) != string(after) {
			t.Fatal("file was not restored exactly")
		}
	}
	_, err = m.CommitFAQ("g", nil, func(string) error {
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

func TestFAQEntryAtAndMetadataTagsCompatibility(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	entries := []*FAQEntry{
		{
			Question:   "领券接口为什么返回 4009",
			Conclusion: "库存预占校验未通过，详见 CouponService.java:88\n## 补充说明\n支持幂等重试",
			PinnedBy:   "管理员",
			ReviewCode: "abc1234567",
			Snapshot:   "orders@release/1.0(a1b2c3d)",
			Env:        "SIT3",
		},
		{
			Conclusion: "手动置顶无问题标题结论\n## [2026-01-01 00:00] (pinned by 别人)\n内嵌伪标题正文",
			PinnedBy:   "管理员",
			Env:        "SIT6",
		},
	}
	for i, e := range entries {
		num, err := m.CommitFAQ("g", e, func(string) error { return nil })
		if err != nil || num != i+1 {
			t.Fatalf("CommitFAQ #%d got (%d, %v)", i+1, num, err)
		}
	}
	faq := m.ReadFAQ("g")
	if codes := PinnedReviewCodes(faq); len(codes) != 1 || codes[0] != "abc1234567" {
		t.Fatalf("unexpected PinnedReviewCodes: %#v", codes)
	}
	if CountFAQ(faq) != 2 {
		t.Fatalf("expected 2 entries, got %d:\n%s", CountFAQ(faq), faq)
	}
	sums := FAQSummaries(faq)
	if len(sums) != 2 || sums[0] != "领券接口为什么返回 4009" || sums[1] != "手动置顶无问题标题结论" {
		t.Fatalf("unexpected summaries with metadata tags: %#v\n%s", sums, faq)
	}
	first, err := FAQEntryAt(faq, 1)
	if err != nil || !strings.Contains(first, "- 快照：orders@release/1.0(a1b2c3d) · 环境：SIT3") || !strings.Contains(first, "## 补充说明") {
		t.Fatalf("entry #1 mismatch: err=%v\n%s", err, first)
	}
	second, err := FAQEntryAt(faq, 2)
	if err != nil || !strings.Contains(second, "- 环境：SIT6") || !strings.Contains(second, "内嵌伪标题正文") {
		t.Fatalf("entry #2 mismatch: err=%v\n%s", err, second)
	}
	for _, invalid := range []int{-1, 0, 3} {
		if _, err := FAQEntryAt(faq, invalid); !errors.Is(err, ErrFAQNumber) {
			t.Fatalf("expected ErrFAQNumber for %d, got %v", invalid, err)
		}
	}
	if err := m.DeleteFAQ("g", 1, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after := m.ReadFAQ("g")
	only, err := FAQEntryAt(after, 1)
	if err != nil || !strings.Contains(only, "手动置顶无问题标题结论") || strings.Contains(only, "4009") {
		t.Fatalf("entry numbering after delete mismatch: err=%v\n%s", err, only)
	}
}
