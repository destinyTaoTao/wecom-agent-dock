package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestArchiveQuotedRequirement(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "start", "owner", "/init")
	save := func(id, user, text string) {
		b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{ChatID: "g", ChatType: "group", UserID: user, MsgID: id, Text: text, HasQuote: true, QuoteText: "重复生成订单要返回原单号。password=private-fixture\n电话 13800000001", ReplyCtx: wecom.ReplyContext{ReqID: id, ChatID: "g"}})
	}
	save("no", "member", "/doc 保存 验收")
	save("list", "owner", "/doc")
	if docs, err := b.ws.ListDocs("g"); err != nil || len(docs) != 0 {
		t.Fatal("implicit or unauthorized write")
	}
	save("yes", "owner", "/doc 保存 验收")
	data, err := os.ReadFile(filepath.Join(b.ws.DocsDir("g"), "验收.md"))
	if err != nil || !strings.Contains(string(data), "原单号") || strings.Contains(string(data), "private-fixture") || strings.Contains(string(data), "13800000001") {
		t.Fatalf("sanitized text not archived: %v", err)
	}
	dispatch(b, tr, "ask", "member", "请核对重复下单规则")
	if len(a.calls) != 1 || !strings.Contains(a.calls[0].UserPrompt, "验收.md") {
		t.Fatal("archive not shared with current group")
	}
	if docs, _ := b.ws.ListDocs("other"); len(docs) != 0 {
		t.Fatal("archive copied to other room")
	}
}
