package workspace

import (
	"errors"
	"regexp"
	"strings"
)

// Only headings written by CommitFAQ delimit records. Answers may contain
// arbitrary Markdown headings of their own, including copies of past FAQs.
var faqHeading = regexp.MustCompile(`(?m)^## \[[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}\](?: \(pinned by [^\r\n]*\))?\r?$`)

func escapeFAQHeadings(text string) string {
	return faqHeading.ReplaceAllStringFunc(text, func(s string) string { return "\\" + s })
}

func CountFAQ(text string) int {
	return len(faqHeading.FindAllStringIndex(text, -1))
}

func FAQSummaries(text string) []string {
	headings := faqHeading.FindAllStringIndex(text, -1)
	summaries := make([]string, len(headings))
	for i, h := range headings {
		end := len(text)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		summaries[i] = "（无摘要）"
		for line := range strings.SplitSeq(text[h[1]:end], "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "- 复盘编号：") || strings.HasPrefix(line, "- 快照：") || strings.HasPrefix(line, "- 环境：") {
				continue
			}
			summaries[i] = truncateRunes(strings.TrimPrefix(line, "- 问题："), 80)
			break
		}
	}
	return summaries
}

// PinnedReviewCodes extracts the unique review codes recorded in active FAQ entries.
func PinnedReviewCodes(text string) []string {
	headings := faqHeading.FindAllStringIndex(text, -1)
	var codes []string
	seen := make(map[string]struct{})
	for i, h := range headings {
		end := len(text)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		for line := range strings.SplitSeq(text[h[1]:end], "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if after, ok := strings.CutPrefix(line, "- 复盘编号："); ok {
				if code := strings.TrimSpace(after); code != "" {
					if _, dup := seen[code]; !dup {
						seen[code] = struct{}{}
						codes = append(codes, code)
					}
				}
				continue
			}
			if strings.HasPrefix(line, "- 快照：") || strings.HasPrefix(line, "- 环境：") || strings.HasPrefix(line, "- 问题：") {
				continue
			}
			break
		}
	}
	return codes
}

var ErrFAQNumber = errors.New("FAQ 编号不存在，请先发 /faq list 核对最新编号")

// FAQEntryAt returns the exact 1-based FAQ entry matching FAQSummaries and DeleteFAQ.
func FAQEntryAt(text string, number int) (string, error) {
	headings := faqHeading.FindAllStringIndex(text, -1)
	if number < 1 || number > len(headings) {
		return "", ErrFAQNumber
	}
	end := len(text)
	if number < len(headings) {
		end = headings[number][0]
	}
	return strings.TrimSpace(text[headings[number-1][0]:end]), nil
}

// DeleteFAQ removes one numbered entry while holding the same room lock and
// using the same compensation path as adding an entry.
func (m *Manager) DeleteFAQ(chatID string, number int, commit func(string) error) error {
	return m.commitNote(chatID, m.FAQFile(chatID), func(before string) (string, error) {
		headings := faqHeading.FindAllStringIndex(before, -1)
		if number < 1 || number > len(headings) {
			return "", ErrFAQNumber
		}
		end := len(before)
		if number < len(headings) {
			end = headings[number][0]
		}
		return before[:headings[number-1][0]] + before[end:], nil
	}, commit)
}
