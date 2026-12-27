package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func TestQuoteRequiresDistinctMeaningfulPublicText(t *testing.T) {
	b, _, _ := fixture(t)
	shared := strings.Repeat("下游未返回请求结果，建议先检查网络。", 10)
	for i, detail := range []string{"甲服务重试达到阈值，操作失败退出", "乙服务消费延迟，稍后重试成功"} {
		if err := b.store.SaveRecentReply(&store.RecentReply{StreamID: detail, ChatID: "g", UserID: "owner", Question: "问题" + detail, Answer: shared + detail, CreatedAt: time.Now().Unix() + int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"**************", "================", "**重试**********", shared} {
		if got := b.findRelatedGroupQA("g", "dev", "原因呢", q); got != "" {
			t.Errorf("ambiguous quote attached %q", got)
		}
	}
	if got := b.findRelatedGroupQA("g", "dev", "原因呢", shared+"甲服务重试达到阈值，操作失败退出"); !strings.Contains(got, "问题甲服务") || strings.Contains(got, "问题乙服务") {
		t.Errorf("long quote failed to distinguish equal prefixes: %q", got)
	}
	if got := b.findRelatedGroupQA("other", "dev", "原因呢", shared); got != "" {
		t.Fatal("cross-room context")
	}
}

func TestWorkOnlySkipsObviousEntertainmentButKeepsDomainQuestions(t *testing.T) {
	b, adp, tr := fixture(t)
	dispatch(b, tr, "init", "owner", "/init")
	for i, q := range []string{"给我讲个笑话吧", "帮我写一篇小说", "今天的星座运势怎么样？", "推荐几部电影", "陪我聊聊天"} {
		dispatch(b, tr, "reject"+string(rune('a'+i)), "dev", q)
		if !strings.Contains(tr.latest(), "工作") {
			t.Errorf("unexpected response for %s: %s", q, tr.latest())
		}
	}
	if len(adp.calls) > 0 {
		t.Fatal("obvious entertainment reached an agent")
	}
	for i, q := range []string{"电影推荐接口为什么返回空", "帮我查小说频道的订单状态", "讲笑话功能的提示词怎么测试", "今天呢？"} {
		dispatch(b, tr, "work"+string(rune('a'+i)), "dev", q)
	}
	b.cfg.WorkOnly = new(bool)
	dispatch(b, tr, "disabled", "dev", "推荐几部电影")
	if len(adp.calls) != 5 {
		t.Fatalf("legitimate questions were lost: %d", len(adp.calls))
	}
}
