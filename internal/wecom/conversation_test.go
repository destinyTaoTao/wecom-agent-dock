package wecom

import (
	"encoding/json"
	"testing"
)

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
