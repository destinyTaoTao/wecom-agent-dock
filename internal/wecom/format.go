package wecom

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	reBoldTrailingPunct   = regexp.MustCompile(`\*\*([^*\n]+?)([：；，。！？、…—～·:;,.!?~）】》」』”’)\]]+)\*\*`)
	reInlineCodeSpan      = regexp.MustCompile("`[^`\n]+`")
	reLeadingMentionWeCom = regexp.MustCompile(`^[@＠][^\r\n\x{2005}@＠]{1,80}\x{2005}`)
	reLeadingMention      = regexp.MustCompile(`^[@＠][^\s\p{Z}]{1,80}(?:[\s\p{Z}]+|$)`)
	reLegacySelfStop      = regexp.MustCompile(`^[@＠][A-Z][a-zA-Z0-9_-]{0,39} [A-Z][a-zA-Z0-9_-]{0,39}[ \t\x{3000}]+([/／](?i:stop))$`)
	pairedOpeners         = map[rune]rune{
		'）': '（', '】': '【', '》': '《', '」': '「', '』': '『', '”': '“', '’': '‘',
		')': '(', ']': '[',
	}

	rePEMBlock        = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----.*?-----END [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
	reUnclosedPEM     = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----.*$`)
	reBearerToken     = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{16,}`)
	reBasicAuth       = regexp.MustCompile("(?i)\\b(Authorization[\"'`]?\\s*[:=]\\s*[\"'`]?Basic\\s+)[A-Za-z0-9._~+/=-]{8,}")
	reCookieHeader    = regexp.MustCompile("(?i)\\b((?:set[-_])?cookie\\s*:\\s*)(?:[\\x21\\x23-\\x26\\x28-\\x5f\\x61-\\x7e][\\x20\\x21\\x23-\\x26\\x28-\\x5f\\x61-\\x7e]*=[\\x20\\x21\\x23-\\x26\\x28-\\x5f\\x61-\\x7e]*[\\x21\\x23-\\x26\\x28-\\x5f\\x61-\\x7e])")
	reOpenAIKey       = regexp.MustCompile(`\b(sk|pk)-[A-Za-z0-9_-]{16,}\b`)
	reAWSKey          = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	reGitHubToken     = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})\b`)
	reURIEmbeddedPass = regexp.MustCompile(`(?i)\b((?:mysql|postgres(?:ql)?|rediss?|mongodb(?:\+srv)?|amqps?|https?)://[^/\s?"'<>#@:]*:)([^/\s?"'<>#@]+)(@)`)
	reJWT             = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	reKeyValueSec     = regexp.MustCompile("(?i)\\b((?:(?:[a-z0-9][a-z0-9_-]*)?(?:password|passwd|secret)|(?:[a-z0-9][a-z0-9_-]*)?(?:secret_?key|api_?key|access_?key(?:_?id)?|private_?key)|bot_id|(?:set[-_])?cookie|(?:(?:access|refresh|auth|api|session|id|private|bearer)[-_]?)?token)(?:[\"'`]|\\*{1,2})?\\s*[=:]\\s*(?:\\*{1,2}\\s*)?)(?:\"([\\x21\\x23-\\x7e][\\x20\\x21\\x23-\\x7e]{4,}[\\x21\\x23-\\x7e])\"|'([\\x21-\\x26\\x28-\\x7e][\\x20\\x21-\\x26\\x28-\\x7e]{4,}[\\x21-\\x26\\x28-\\x7e])'|`([\\x21-\\x5f\\x61-\\x7e][\\x20\\x21-\\x5f\\x61-\\x7e]{4,}[\\x21-\\x5f\\x61-\\x7e])`|([\"']?)([\\x21\\x23-\\x25\\x28\\x2a\\x2b\\x2d-\\x3a\\x3d\\x3f-\\x5c\\x5e\\x5f\\x61-\\x7c\\x7e]{6,}))")
	reGrantURL        = regexp.MustCompile(`(?i)(?:https?:[\\/]*)?work\.weixin\.qq\.com[\\/]+ai[\\/]+aihelper[\\/]+authorizationlist[^\s<>"'）)]*`)
	reGrantID         = regexp.MustCompile(`(?i)\b((?:str_)?aibotid)["']?\s*(?:[:=]|%3d)\s*["']?[^\s"'&;,)\]}]+`)

	nonSecretCodeWords = map[string]bool{
		"string":    true,
		"number":    true,
		"integer":   true,
		"boolean":   true,
		"object":    true,
		"array":     true,
		"undefined": true,
		"enabled":   true,
		"disabled":  true,
		"required":  true,
		"optional":  true,
		"nullable":  true,
		"omitempty": true,
	}
)

// CleanText normalizes line endings and removes invisible zero-width spaces.
func CleanText(s string) string {
	return strings.TrimSpace(normalizeText(s))
}

func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\u200b", "")
}

// StripLeadingMention strips a single leading @mention in group messages while
// keeping interior mentions, indentation, and newlines intact.
func StripLeadingMention(raw, botID, aibotID string) string {
	return stripLeadingMention(raw, botID, aibotID, "")
}

func stripLeadingMention(raw, botID, aibotID, name string) string {
	leftTrimmed := strings.TrimLeftFunc(normalizeText(raw), unicode.IsSpace)
	text := strings.TrimSpace(leftTrimmed)
	if text == "" {
		return ""
	}
	// Match configured multi-word names and exact IDs before interpreting any
	// whitespace in the remaining prose as part of a display name.
	aibotID, botID, name = strings.TrimSpace(aibotID), strings.TrimSpace(botID), strings.TrimSpace(name)
	if !strings.ContainsAny(name, " \t　") {
		name = "" // Ordinary single-word names are covered by the generic matcher.
	}
	for _, id := range []string{name, aibotID, botID} {
		if id == "" {
			continue
		}
		for _, prefix := range []string{"@" + id, "＠" + id} {
			if strings.HasPrefix(text, prefix) {
				rest := text[len(prefix):]
				if rest == "" {
					return ""
				}
				r, _ := utf8.DecodeRuneInString(rest)
				if unicode.IsSpace(r) || ((id == aibotID || id == botID) && (r == '/' || r == '／')) {
					return strings.TrimSpace(rest)
				}
			}
		}
	}
	if loc := reLeadingMentionWeCom.FindStringIndex(leftTrimmed); loc != nil {
		return strings.TrimSpace(leftTrimmed[loc[1]:])
	}
	// Some clients send a two-word display name with ordinary spaces.
	// In this ambiguous form accept only a title-cased name followed by
	// self-cancellation, never a command with a target or arguments.
	if match := reLegacySelfStop.FindStringSubmatch(text); match != nil {
		return match[1]
	}
	if loc := reLeadingMention.FindStringIndex(text); loc != nil {
		return strings.TrimSpace(text[loc[1]:])
	}
	return text
}

// RedactSecrets masks obvious secrets/credentials before sending to WeCom or logs
// while leaving normal paths (e.g. pwd: C:\samples\orders) and numeric counters intact.
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = rePEMBlock.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = reUnclosedPEM.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = reGrantURL.ReplaceAllString(s, "[企微授权入口已隐藏]")
	s = reGrantID.ReplaceAllString(s, "[企微机器人标识已隐藏]")
	s = reURIEmbeddedPass.ReplaceAllString(s, "${1}[REDACTED]${3}")
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reBasicAuth.ReplaceAllString(s, "${1}[REDACTED]")
	s = reCookieHeader.ReplaceAllString(s, "${1}[REDACTED]")
	s = reOpenAIKey.ReplaceAllString(s, "${1}-[REDACTED]")
	s = reAWSKey.ReplaceAllString(s, "[REDACTED_AWS_KEY]")
	s = reGitHubToken.ReplaceAllString(s, "[REDACTED_GITHUB_TOKEN]")
	s = reJWT.ReplaceAllString(s, "[REDACTED_JWT]")
	s = reKeyValueSec.ReplaceAllStringFunc(s, func(match string) string {
		parts := reKeyValueSec.FindStringSubmatch(match)
		if len(parts) < 7 {
			return match
		}
		prefix := parts[1]
		switch {
		case parts[2] != "":
			if shouldSkipRedactedKV(parts[2]) {
				return match
			}
			return prefix + `"[REDACTED]"`
		case parts[3] != "":
			if shouldSkipRedactedKV(parts[3]) {
				return match
			}
			return prefix + `'[REDACTED]'`
		case parts[4] != "":
			if shouldSkipRedactedKV(parts[4]) {
				return match
			}
			return prefix + "`[REDACTED]`"
		default:
			if shouldSkipRedactedKV(parts[6]) {
				return match
			}
			return prefix + parts[5] + "[REDACTED]"
		}
	})
	return s
}

func shouldSkipRedactedKV(val string) bool {
	if strings.HasPrefix(val, "[REDACTED") {
		return true
	}
	return nonSecretCodeWords[strings.ToLower(val)]
}

// RepairBoldFlanking fixes CommonMark closing-delimiter flanking issues in WeCom
// markdown (e.g. "**标题：**内容" -> "**标题**：内容") outside fenced and inline code.
func RepairBoldFlanking(s string) string {
	if !strings.Contains(s, "**") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	inFence := false
	var fenceChar byte
	for _, line := range strings.SplitAfter(s, "\n") {
		isFence, nextInFence, nextFenceChar := fenceState(line, inFence, fenceChar)
		if inFence || isFence {
			out.WriteString(line)
		} else {
			out.WriteString(repairBoldLine(line))
		}
		inFence, fenceChar = nextInFence, nextFenceChar
	}
	return out.String()
}

func fenceState(line string, inFence bool, fenceChar byte) (bool, bool, byte) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return false, inFence, fenceChar
	}
	c := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == c {
		n++
	}
	if n < 3 {
		return false, inFence, fenceChar
	}
	rest := trimmed[n:]
	if !inFence {
		if strings.ContainsRune(rest, rune(c)) {
			return false, false, 0
		}
		return true, true, c
	}
	if c == fenceChar && strings.TrimSpace(rest) == "" {
		return true, false, 0
	}
	return false, inFence, fenceChar
}

func repairBoldLine(line string) string {
	spans := reInlineCodeSpan.FindAllStringIndex(line, -1)
	if len(spans) == 0 {
		return repairBoldText(line)
	}
	var b strings.Builder
	b.Grow(len(line))
	pos := 0
	for i, sp := range spans {
		b.WriteString(line[pos:sp[0]])
		b.WriteString("\x00code-" + strconv.Itoa(i) + "\x00")
		pos = sp[1]
	}
	b.WriteString(line[pos:])
	repaired := repairBoldText(b.String())
	for i, sp := range spans {
		repaired = strings.Replace(repaired, "\x00code-"+strconv.Itoa(i)+"\x00", line[sp[0]:sp[1]], 1)
	}
	return repaired
}

func repairBoldText(s string) string {
	if !strings.Contains(s, "**") {
		return s
	}
	matches := reBoldTrailingPunct.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		if start < pos || !needsBoldRepair(s, start, end) {
			continue
		}
		inner := s[m[2]:m[3]]
		punct := s[m[4]:m[5]]
		repl := "**" + inner + "**" + punct
		for _, r := range punct {
			if opener, ok := pairedOpeners[r]; ok &&
				strings.Count(inner, string(opener)) > strings.Count(inner, string(r)) {
				repl = "**" + inner + punct + "** "
				break
			}
		}
		b.WriteString(s[pos:start])
		b.WriteString(repl)
		pos = end
	}
	if pos == 0 {
		return s
	}
	b.WriteString(s[pos:])
	return b.String()
}

func needsBoldRepair(s string, start, end int) bool {
	if start > 0 && s[start-1] == '*' {
		return false
	}
	if start+2 < len(s) && s[start+2] == '*' {
		return false
	}
	if end >= 3 && s[end-3] == '*' {
		return false
	}
	if end < len(s) && s[end] == '*' {
		return false
	}
	if end >= len(s) {
		return false
	}
	next, _ := utf8.DecodeRuneInString(s[end:])
	return !unicode.IsSpace(next) && !unicode.IsPunct(next)
}

// SplitByBytes splits UTF-8 text into chunks of at most maxBytes bytes,
// preferring paragraph, line, sentence, and soft boundaries while preserving
// fenced code blocks across splits so WeCom Markdown renders cleanly.
func SplitByBytes(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var parts []string
	for len(s) > maxBytes {
		cut := semanticCut(s, maxBytes)
		chunk := s[:cut]
		rest := s[cut:]

		// If the split occurred inside an open fenced code block (``` or ~~~),
		// close the fence cleanly at the end of this chunk and re-open it in the next.
		if openHeader, closeFence, inFence := trailingOpenFence(chunk); inFence && rest != "" {
			closer := "\n" + closeFence
			reopen := openHeader + "\n"
			// Repeating a very long fence header could consume the whole
			// next part and prevent the splitter from ever advancing.
			if len(reopen) < maxBytes/2 && len(closer)+len(reopen)+8 < maxBytes {
				if len(chunk)+len(closer) > maxBytes {
					cut = semanticCut(s, maxBytes-len(closer))
					chunk = s[:cut]
					rest = s[cut:]
					openHeader, closeFence, inFence = trailingOpenFence(chunk)
					closer = "\n" + closeFence
					reopen = openHeader + "\n"
				}
				if inFence && len(reopen) < cut && len(chunk)+len(closer) <= maxBytes {
					chunk = strings.TrimRight(chunk, "\n") + closer
					rest = reopen + strings.TrimLeft(rest, "\n")
				}
			}
		}

		parts = append(parts, chunk)
		s = rest
	}
	if s != "" {
		parts = append(parts, s)
	}
	return parts
}

func trailingOpenFence(chunk string) (openHeader, closeFence string, inFence bool) {
	var fenceChar byte
	for _, line := range strings.SplitAfter(chunk, "\n") {
		trimmed := strings.TrimSpace(line)
		isFence, nextIn, nextChar := fenceState(line, inFence, fenceChar)
		if isFence {
			if nextIn {
				n := 0
				for n < len(trimmed) && trimmed[n] == nextChar {
					n++
				}
				openHeader = trimmed
				closeFence = strings.Repeat(string(nextChar), n)
			} else {
				openHeader = ""
				closeFence = ""
			}
		}
		inFence, fenceChar = nextIn, nextChar
	}
	return openHeader, closeFence, inFence
}

func semanticCut(s string, maxBytes int) int {
	var paragraphs, lines, sentences, soft []int
	prevNL := false
	for i, r := range s {
		if i >= maxBytes {
			break
		}
		sz := utf8.RuneLen(r)
		if sz < 0 {
			sz = 1
		}
		next := i + sz
		if next > maxBytes {
			break
		}
		switch {
		case r == '\n' && prevNL:
			paragraphs = append(paragraphs, next)
		case r == '\n':
			lines = append(lines, next)
		case r == '。' || r == '！' || r == '？' || r == '；' || r == '.' || r == '!' || r == '?' || r == ';':
			sentences = append(sentences, next)
		case r == '，' || r == ',' || r == ' ' || r == '\t':
			soft = append(soft, next)
		}
		prevNL = r == '\n'
	}
	for _, spec := range []struct {
		list []int
		pct  int
	}{
		{paragraphs, 70},
		{lines, 80},
		{sentences, 85},
		{soft, 90},
	} {
		minCut := max(1, maxBytes*spec.pct/100)
		best := 0
		for _, c := range spec.list {
			if c >= minCut {
				best = c
			}
		}
		if best > 0 {
			return best
		}
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	if end == 0 {
		_, sz := utf8.DecodeRuneInString(s)
		return max(1, sz)
	}
	return end
}
