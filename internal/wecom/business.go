package wecom

import "regexp"

var (
	mobilePattern   = regexp.MustCompile(`\b(1[3-9][0-9])[- ]?[0-9]{4}[- ]?([0-9]{4})\b`)
	identityPattern = regexp.MustCompile(`\b[1-9][0-9]{5}(?:19|20)[0-9]{2}(?:0[1-9]|1[012])(?:0[1-9]|[12][0-9]|3[01])[0-9]{3}[0-9xX]\b`)
	emailPattern    = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@([a-zA-Z0-9.\-]+\.[a-zA-Z]{2,})`)
)

// MaskBusiness protects common personal fields without shortening order or trace IDs.
// RedactSecrets is mandatory and independent of the business visibility setting.
func MaskBusiness(s string) string {
	s = identityPattern.ReplaceAllString(s, "[证件号已隐藏]")
	s = mobilePattern.ReplaceAllString(s, "$1****$2")
	return emailPattern.ReplaceAllString(s, "***@$1")
}

func ReplyText(s string, original bool) string {
	s = RedactSecrets(s)
	if original {
		return s
	}
	return MaskBusiness(s)
}
