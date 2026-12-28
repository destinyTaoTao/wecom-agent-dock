package wecom

import (
	"regexp"
	"strings"
)

var (
	mobilePattern   = regexp.MustCompile(`(1[3-9][0-9])[- ]?[0-9]{4}[- ]?([0-9]{4})`)
	identityPattern = regexp.MustCompile(`[1-9][0-9]{5}(?:19|20)[0-9]{2}(?:0[1-9]|1[012])(?:0[1-9]|[12][0-9]|3[01])[0-9]{3}[0-9xX]`)
	emailPattern    = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@([a-zA-Z0-9.\-]+\.[a-zA-Z]{2,})`)
)

// MaskBusiness protects common personal fields without shortening order or trace IDs.
// RedactSecrets is mandatory and independent of the business visibility setting.
func MaskBusiness(s string) string {
	s = maskIdentities(s)
	s = emailPattern.ReplaceAllString(s, "***@$1")
	return maskMobiles(s)
}

func maskIdentities(s string) string {
	if s == "" {
		return ""
	}
	var out strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		m := identityPattern.FindStringIndex(s[pos:])
		if m == nil {
			break
		}
		start := pos + m[0]
		end := pos + m[1]
		if (start > 0 && isASCIIAlnum(s[start-1])) || (end < len(s) && isASCIIAlnum(s[end])) {
			pos = start + 1
			continue
		}
		if out.Cap() == 0 {
			out.Grow(len(s))
		}
		out.WriteString(s[last:start])
		out.WriteString("[证件号已隐藏]")
		last = end
		pos = end
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func maskMobiles(s string) string {
	if s == "" {
		return ""
	}
	var out strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		m := mobilePattern.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		start := pos + m[0]
		end := pos + m[1]
		if !hasValidMobileLeftBoundary(s, start) || !hasValidMobileRightBoundary(s, end) {
			pos = start + 1
			continue
		}
		if out.Cap() == 0 {
			out.Grow(len(s))
		}
		out.WriteString(s[last:start])
		out.WriteString(s[pos+m[2] : pos+m[3]])
		out.WriteString("****")
		out.WriteString(s[pos+m[4] : pos+m[5]])
		last = end
		pos = end
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func hasValidMobileLeftBoundary(s string, start int) bool {
	if start == 0 || !isASCIIAlnum(s[start-1]) {
		return true
	}
	// Allow attached China country dialing code (+86138... or 86138...).
	if start >= 2 && s[start-2:start] == "86" {
		if start == 2 || !isASCIIAlnum(s[start-3]) {
			return true
		}
	}
	return false
}

func hasValidMobileRightBoundary(s string, end int) bool {
	return end >= len(s) || !isASCIIAlnum(s[end])
}

func isASCIIAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func ReplyText(s string, original bool) string {
	s = RedactSecrets(s)
	if original {
		return s
	}
	return MaskBusiness(s)
}
