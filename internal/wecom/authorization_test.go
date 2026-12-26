package wecom

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"strings"
	"testing"
	"time"
)

const grantFixtureURL = "https://work.weixin.qq.com/ai/aiHelper/authorizationList?from=cli&forceInnerBrowser=1&aibotid=12345&str_aibotid=fixture-agent&type=contact&ww_vw=500&ww_vh=700&for_native=1&bar_style_type=1&pc_bar_bg=%23ffffff&hide_more_btn=1"

func grantFixture(link string) string {
	raw, _ := json.Marshal(map[string]any{"errcode": 850003, "errmsg": "authorization expired", "help_message": "当前机器人通讯录使用权限已过期，[点击这里](" + link + ") 授权"})
	return string(raw)
}

func TestGrantPNGContrastOwnershipAndExpiry(t *testing.T) {
	a := ParseCLIAuthorization(grantFixture(grantFixtureURL))
	if !a.Valid() || !a.ForBot("fixture-agent") || a.ForBot("12345") || a.ForBot("other") {
		t.Fatal("wrong account check")
	}
	j, _ := json.Marshal(a)
	if strings.Contains(fmt.Sprintf("%s %v %+v %#v %s", a, a, a, a, j), "fixture-agent") {
		t.Fatal("capability exposed to logs")
	}
	data, err := a.PNG()
	if err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	w, h := im.Bounds().Dx(), im.Bounds().Dy()
	if w != h || w > 490 || w < 200 {
		t.Fatal("QR size")
	}
	dark := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, a := im.At(x, y).RGBA()
			if r != g || g != b || a != 65535 || (r != 0 && r != 65535) {
				t.Fatal("expected opaque black/white")
			}
			if r == 0 {
				if x < 4 || y < 4 || x >= w-4 || y >= h-4 {
					t.Fatal("missing quiet zone")
				}
				dark++
			}
		}
	}
	if dark < w*h/4 || dark > w*h*3/4 {
		t.Fatal("unreadable QR code")
	}
	a.issued = time.Now().Add(-6 * time.Minute)
	if _, err = a.PNG(); err == nil || a.Valid() || a.ForBot("fixture-agent") {
		t.Fatal("expired grant")
	}
}

func TestGrantOnlyOfficialStructuredError(t *testing.T) {
	for i, raw := range []string{
		grantFixtureURL, strings.Replace(grantFixture(grantFixtureURL), "850003", "0", 1),
		grantFixture(strings.Replace(grantFixtureURL, "https:", "http:", 1)),
		grantFixture(strings.Replace(grantFixtureURL, ".qq.com", ".qq.com.example.invalid", 1)),
		grantFixture(strings.Replace(grantFixtureURL, "authorizationList", "other", 1)),
		grantFixture(grantFixtureURL + "&redirect_uri=https%3A%2F%2Fexample.invalid"),
		grantFixture(grantFixtureURL + "&type=other"), grantFixture(grantFixtureURL + "#fragment"),
		grantFixture(grantFixtureURL + ") [another](" + grantFixtureURL),
		grantFixture("https://work.weixin.qq.com/ai/aiHelper/authorizationList?type=contact"),
		grantFixture(grantFixtureURL + strings.Repeat("a", 1600)), `{"errcode":850003,"errmsg":"expired"}`,
	} {
		if ParseCLIAuthorization(raw) != nil {
			t.Errorf("untrusted input %d", i)
		}
	}
}

func TestGrantRedactionEvenForRawReplies(t *testing.T) {
	for i, raw := range []string{grantFixtureURL, grantFixture(grantFixtureURL),
		strings.ReplaceAll(grantFixtureURL, "/", `\/`),
		"aibotid=fixture-agent&str_aibotid=fixture-agent", `{"str_aibotid": "fixture-agent"}`,
		"str_aibotid%3Dfixture-agent", "https://work.weixin.qq.com/ai/aiHelper/authorizationList?str_aibotid=fix"} {
		for _, rawMode := range []bool{true, false} {
			got := ReplyText(raw, rawMode)
			if strings.Contains(got, "fixture-agent") || strings.Contains(got, "authorizationList") || strings.Contains(got, "12345") || got != RedactSecrets(got) {
				t.Errorf("leak %d", i)
			}
		}
	}
	ordinary := "https://work.weixin.qq.com/other?type=contact"
	if RedactSecrets(ordinary) != ordinary {
		t.Fatal("ordinary links should remain usable")
	}
}
