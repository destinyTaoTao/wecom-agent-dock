package wecom

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// CLIAuthorization is a short-lived capability. Never serialize its URL, expose
// it as an error message, or take a URL from chat or the assistant's prose.
type CLIAuthorization struct {
	link   string
	issued time.Time
}

func (*CLIAuthorization) Error() string      { return "企微 CLI 需要授权" }
func (a *CLIAuthorization) GoString() string { return a.Error() }

// ExpiresAt is fixed when the CLI denial arrives, not when the turn finishes.
func (a *CLIAuthorization) ExpiresAt() time.Time {
	if a == nil {
		return time.Time{}
	}
	return a.issued.Add(5 * time.Minute)
}

func (a *CLIAuthorization) Valid() bool {
	return a != nil && a.link != "" && time.Now().Before(a.ExpiresAt())
}

func (a *CLIAuthorization) ForBot(id string) bool {
	if !a.Valid() || id == "" {
		return false
	}
	u, err := url.Parse(a.link)
	if err != nil {
		return false
	}
	q := u.Query()
	// The string identifier is authoritative when both forms are present.
	if s := q.Get("str_aibotid"); s != "" {
		return s == id
	}
	return q.Get("aibotid") == id
}

func (a *CLIAuthorization) PNG() ([]byte, error) {
	if !a.Valid() {
		return nil, errors.New("企微授权入口已过期")
	}
	qr, err := qrcode.New(a.link, qrcode.Medium)
	if err != nil {
		return nil, errors.New("无法生成企微授权二维码")
	}
	// Integral modules and the library's white quiet zone keep the code legible.
	return qr.PNG(-max(2, min(7, 490/len(qr.Bitmap()))))
}

var grantMarkdown = regexp.MustCompile(`\]\((https://work\.weixin\.qq\.com/ai/aiHelper/authorizationList\?[^()\s]+)\)`)

// ParseCLIAuthorization accepts a failed wecom-cli response only. CLI help text
// is untrusted. Only the fixed first-party grant page can become a QR code.
func ParseCLIAuthorization(raw string) *CLIAuthorization {
	if len(raw) > 64<<10 || !strings.Contains(raw, "help_message") {
		return nil
	}
	var result struct {
		Code int    `json:"errcode"`
		Help string `json:"help_message"`
	}
	if json.Unmarshal([]byte(raw), &result) != nil || result.Code == 0 {
		return nil
	}
	matches := grantMarkdown.FindAllStringSubmatch(result.Help, 2)
	if len(matches) != 1 {
		return nil
	}
	link := matches[0][1]
	if len(link) > 1500 || strings.ContainsAny(link, "#\\") {
		return nil
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host != "work.weixin.qq.com" || u.User != nil || u.Path != "/ai/aiHelper/authorizationList" {
		return nil
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Get("aibotid") == "" && q.Get("str_aibotid") == "" {
		return nil
	}
	for k, vs := range q {
		switch k {
		case "from", "forceInnerBrowser", "aibotid", "str_aibotid", "type", "ww_vw", "ww_vh", "for_native", "bar_style_type", "pc_bar_bg", "hide_more_btn":
		default:
			return nil
		}
		if len(vs) != 1 || len(vs[0]) > 256 || strings.ContainsAny(vs[0], ":\\\r\n\x00&?") {
			return nil
		}
	}
	return &CLIAuthorization{link: link, issued: time.Now()}
}
