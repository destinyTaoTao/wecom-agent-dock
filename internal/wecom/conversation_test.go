package wecom

import (
	"encoding/json"
	"testing"
)

func TestGroupMentionInCallback(t *testing.T) {
	var message *IncomingMessage
	c := NewClient(ClientOptions{
		Name: "研发 助手", BotID: "bot123",
		OnMessage: func(_ *Client, m *IncomingMessage) { message = m },
	})
	c.ctx = t.Context()
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"bare_wecom", " @Claude Code\u2005\u200b ", ""},
		{"bare_configured", "@研发 助手", ""},
		{"configured_space", "@研发 助手 /stop", "/stop"},
		{"configured_tab", "@研发 助手\t/stop", "/stop"},
		{"configured_wide", "＠研发 助手　／stop", "／stop"},
		{"configured_newline", "@研发 助手\r\n/stop", "/stop"},
		{"wecom_delimiter", "@其他 机器人\u2005/stop", "/stop"},
		{"plain_self_stop", "@Claude Code /stop", "/stop"},
		{"another_plain_self_stop", "@Dev Helper /stop", "/stop"},
		{"plain_stop_in_prose", "@Dev explain /stop", "explain /stop"},
		{"plain_prose_after_delimiter", "@Dev\u2005Helper /stop", "Helper /stop"},
		{"wecom_prose", "@研发 助手\u2005有人问 /off", "有人问 /off"},
		{"plain_prose", "@研发 助手 请解释 /exec hello", "请解释 /exec hello"},
		{"unknown_prose", "@bot how to /stop", "how to /stop"},
		{"unknown_admin_command", "@bot someone wrote /stop all", "someone wrote /stop all"},
		{"known_id_prose", "@bot123 有人问\u2005/off", "有人问\u2005/off"},
		{"unknown_group_stop", "@Claude Code /stop all", "Code /stop all"},
		{"unknown_multiword_admin", "@Claude Code /off", "Code /off"},
		{"interior_mention", "@bot 问 @同事\u2005/off", "问 @同事\u2005/off"},
		{"tight_id", "@bot123/status", "/status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message = nil
			body := MsgCallbackBody{MsgID: tc.name, ChatType: "group", ChatID: "room", MsgType: "text"}
			body.From.UserID = "reader"
			body.Text.Content = tc.raw
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			c.handleMsgCallback(Frame{Body: raw})
			c.wg.Wait()
			if message == nil || message.Text != tc.want || message.MentionOnly != (tc.want == "") {
				t.Fatalf("callback got %+v, want text %q", message, tc.want)
			}
		})
	}
}

func TestGroupMentionPreservesMixedMessageAndPrivateText(t *testing.T) {
	c := NewClient(ClientOptions{BotID: "bot123"})
	body := MsgCallbackBody{ChatType: "group", MsgType: "mixed", Mixed: &MixedBlock{MsgItem: []MixedItem{
		{MsgType: "text", Text: &TextPayload{Content: "@Claude Code\u2005"}},
		{MsgType: "image", Image: &MediaPayload{URL: "https://example.invalid/image"}},
		{MsgType: "text", Text: &TextPayload{Content: "请看 @同事\u2005发的图"}},
	}}}
	m := c.buildIncomingMessage(&body, ReplyContext{})
	if m == nil || m.Text != "请看 @同事\u2005发的图" || !m.HasMedia() {
		t.Fatalf("mixed callback lost text or media: %+v", m)
	}
	body.Mixed.MsgItem = body.Mixed.MsgItem[:2]
	m = c.buildIncomingMessage(&body, ReplyContext{})
	if m == nil || m.Text != "" || !m.HasMedia() || m.MentionOnly {
		t.Fatalf("mention and image should be media-only: %+v", m)
	}
	body.Mixed.MsgItem = []MixedItem{
		{MsgType: "text", Text: &TextPayload{Content: "@Claude Code /stop"}},
		{MsgType: "text", Text: &TextPayload{Content: "all"}},
	}
	m = c.buildIncomingMessage(&body, ReplyContext{})
	if m == nil || m.Text != "Code /stop\nall" {
		t.Fatalf("self-stop fallback must consider the full message: %+v", m)
	}
	body = MsgCallbackBody{ChatType: "single", MsgType: "text", Text: TextPayload{Content: "@Claude Code /stop"}}
	m = c.buildIncomingMessage(&body, ReplyContext{})
	if m == nil || m.Text != body.Text.Content {
		t.Fatalf("private text changed: %+v", m)
	}
}

func TestBareMentionDoesNotTurnEmptyMessagesIntoCommands(t *testing.T) {
	c := NewClient(ClientOptions{Name: "测试 助手", BotID: "bot123"})
	for _, s := range []string{"", " \u2005", "\u200b\r\n"} {
		body := MsgCallbackBody{ChatType: "group", MsgType: "text", Text: TextPayload{Content: s}}
		if m := c.buildIncomingMessage(&body, ReplyContext{}); m != nil {
			t.Fatalf("empty message dispatched: %+v", m)
		}
	}
	body := MsgCallbackBody{ChatType: "group", MsgType: "text", Text: TextPayload{Content: "@测试 助手\u2005"}}
	body.Quote = &QuoteBlock{MsgType: "text", Text: &TextPayload{Content: "原始问题"}}
	if m := c.buildIncomingMessage(&body, ReplyContext{}); m == nil || m.MentionOnly || m.QuoteText != "原始问题" {
		t.Fatalf("lost quoted content: %+v", m)
	}
}

func TestPrivateAndGroupCallbacksNeverShareState(t *testing.T) {
	var message *IncomingMessage
	var feedback *FeedbackEvent
	client := NewClient(ClientOptions{
		OnMessage:  func(_ *Client, m *IncomingMessage) { message = m },
		OnFeedback: func(_ *Client, f *FeedbackEvent) { feedback = f },
	})
	client.ctx = t.Context()
	seen := map[string]bool{}
	for _, tc := range []struct{ kind, id, destination string }{
		{"single", "", "reader"},
		{"group", "reader", "reader"},
		{"group", "~dm~reader", "~dm~reader"},
		{"group", "~~dm~reader", "~~dm~reader"},
	} {
		message, feedback = nil, nil
		body := MsgCallbackBody{MsgID: "question", ChatType: tc.kind, ChatID: tc.id, MsgType: "text"}
		body.From.UserID = "reader"
		body.Text.Content = "查项目"
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		client.handleMsgCallback(Frame{Body: raw})
		client.wg.Wait()
		if message == nil || message.ReplyCtx.ChatID != tc.destination || message.ReplyCtx.UserID != "reader" {
			t.Fatalf("wrong recipient for %v", tc)
		}
		if message.ReplyCtx.conversationID() != message.ChatID {
			t.Fatal("quota bucket and session differ")
		}
		if seen[message.ChatID] {
			t.Fatalf("storage identity collision for %v", tc)
		}
		seen[message.ChatID] = true
		event := EventCallbackBody{MsgID: "feedback", ChatType: tc.kind, ChatID: tc.id}
		event.From.UserID = "reader"
		event.Event.EventType = "feedback_event"
		event.Event.FeedbackEvent = &FeedbackEventData{ID: "stream", Type: 1}
		raw, err = json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		client.handleEventCallback(Frame{Body: raw})
		client.wg.Wait()
		if feedback == nil || feedback.ChatID != message.ChatID {
			t.Fatalf("feedback routed elsewhere for %v", tc)
		}
	}
}
