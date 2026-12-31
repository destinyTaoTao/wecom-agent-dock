package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestFeedbackAndReviewAreScopedAndRequireApproval(t *testing.T) {
	b, a, tr := fixture(t)
	send := func(id, user, text string) string {
		t.Helper()
		dispatch(b, tr, id, user, text)
		return tr.latest()
	}
	send("1", "owner", "/init")
	send("2", "member", "订单 ORD7821 的超时原因是什么")
	r, err := b.store.LatestReplyInChat("g")
	if err != nil || r == nil || len(r.StreamID) < 10 {
		t.Fatalf("missing answer: %v", err)
	}
	code := r.StreamID[:10]
	send("3", "other", "另一个问题")
	if got := send("4", "member", "/反馈 有误"); !strings.Contains(got, "待核实") {
		t.Fatal(got)
	}
	if got := b.findRelatedGroupQA("g", "third", "再查 ORD7821", ""); got != "" {
		t.Fatal("disputed answer reused")
	}
	if got := send("5", "member", "/review"); !strings.Contains(got, "管理员") || strings.Contains(got, code) {
		t.Fatal(got)
	}
	if got := send("6", "owner", "/复盘"); !strings.Contains(got, "待核实") || !strings.Contains(got, code) || !strings.Contains(got, "已送达 2") {
		t.Fatal(got)
	}
	if got := send("7", "owner", "/review pin "+code); !strings.Contains(got, "待核实") {
		t.Fatal(got)
	}
	send("8", "member", "/反馈 取消")
	if got := send("9", "owner", "/review 1"); strings.Contains(got, code) {
		t.Fatal(got)
	}
	if got := b.findRelatedGroupQA("g", "third", "再查 ORD7821", ""); got == "" {
		t.Fatal("cancel must restore automatic use")
	}
	send("10", "member", "/feedback good")
	if strings.Contains(b.ws.ReadFAQ("g"), "ORD7821") {
		t.Fatal("untrusted vote automatically published knowledge")
	}
	if got := send("11", "owner", "/review show "+code); !strings.Contains(got, "ORD7821") {
		t.Fatal(got)
	}
	sendMsg(b, &tr.mockTransport, "g2", "group", "owner", "12", "/review show "+code, "")
	if strings.Contains(tr.latest(), "ORD7821") {
		t.Fatal("cross-group review")
	}
	sendMsg(b, &tr.mockTransport, "g", "group", "owner", "13", "/review pin "+code, "quoted suggestion")
	if !strings.Contains(tr.latest(), "直接发送文字") {
		t.Fatal(tr.latest())
	}
	if got := send("14", "owner", "/review pin "+code); !strings.Contains(got, "已收录为 FAQ #1") {
		t.Fatal(got)
	}
	if got := send("15", "owner", "/review pin "+code); !strings.Contains(got, "未重复") {
		t.Fatal(got)
	}
	if got := b.ws.ReadFAQ("g"); !strings.Contains(got, "ORD7821") || strings.Count(got, code) != 1 {
		t.Fatal(got)
	}
	if len(a.calls) != 2 {
		t.Fatal("feedback or review reached the CLI")
	}
	send("16", "member", "继续看看实现")
	if in := a.calls[2].PromptInput; !strings.Contains(in.FAQMD, "ORD7821") || !in.ContextChanged {
		t.Fatal("approved knowledge did not enter next turn")
	}
	send("17", "owner", "/faq clear confirm")
	send("18", "owner", "/pin 回答 token=sample-private-token-7 test@example.com")
	if got := b.ws.ReadFAQ("g"); strings.Contains(got, "sample-private") || strings.Contains(got, "test@example") {
		t.Fatal("private fields persisted to FAQ")
	}
}

func TestWeComFeedbackMissingRoomAndOutOfOrderDelivery(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "start", "owner", "/init")
	dispatch(b, tr, "1", "member", "接口调用失败")
	r, _ := b.store.LatestReplyInChat("g")
	ev := wecom.FeedbackEvent{MsgID: "rate1", StreamID: r.StreamID, Voter: "private-voter", Rating: 1, Comment: "private-feedback", CreateTime: time.Now().Unix() - 2}
	b.HandleFeedback(&ev)
	b.HandleFeedback(&ev)
	ev.Rating = 2
	ev.MsgID = "late-bad"
	ev.CreateTime--
	b.HandleFeedback(&ev)
	ev.ChatID = "other"
	ev.MsgID = "other-bad"
	ev.CreateTime += 2
	b.HandleFeedback(&ev)
	dispatch(b, tr, "2", "owner", "/review")
	got := tr.latest()
	if !strings.Contains(got, "👍 1 / 👎 0") || strings.Contains(got, "private-") {
		t.Fatal(got)
	}
	g, _ := b.store.GetGroup("g")
	if err := b.store.SaveGroup(g, true); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "3", "owner", "/review pin "+r.StreamID[:10])
	if strings.Contains(b.ws.ReadFAQ("g"), r.StreamID[:10]) {
		t.Fatal("old project answer was republished")
	}
	if err := b.store.SaveRecentReply(&store.RecentReply{StreamID: "abcde12345", ChatID: "g", UserID: "member", Agent: "codex:exec", Answer: "private"}); err != nil {
		t.Fatal(err)
	}
	if id, err := b.store.LastPublicStream("g", "member", time.Now().Add(-time.Hour)); err != nil || id != "" {
		t.Fatal("elevated reply became votable")
	}
}
