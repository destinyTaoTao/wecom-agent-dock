package wecom

import (
	"encoding/json"
	"strings"
)

const DefaultWSEndpoint = "wss://openws.work.weixin.qq.com"

// Frame is the unified WeCom AI Bot WebSocket JSON envelope.
type Frame struct {
	Cmd     string          `json:"cmd,omitempty"`
	Headers FrameHeaders    `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode *int            `json:"errcode,omitempty"`
	ErrMsg  string          `json:"errmsg,omitempty"`
}

type FrameHeaders struct {
	ReqID string `json:"req_id"`
}

type MediaPayload struct {
	URL      string `json:"url"`
	Aeskey   string `json:"aeskey"`
	FileName string `json:"filename,omitempty"`
}

type TextPayload struct {
	Content string `json:"content"`
}

type VoicePayload struct {
	Text    string `json:"text,omitempty"`
	Content string `json:"content,omitempty"`
}

func (v VoicePayload) EffectiveText() string {
	if s := strings.TrimSpace(v.Content); s != "" {
		return s
	}
	return strings.TrimSpace(v.Text)
}

type MixedItem struct {
	MsgType string        `json:"msgtype"`
	Text    *TextPayload  `json:"text,omitempty"`
	Image   *MediaPayload `json:"image,omitempty"`
	File    *MediaPayload `json:"file,omitempty"`
}

type MixedBlock struct {
	MsgItem []MixedItem `json:"msg_item"`
}

// QuoteBlock models the quoted message in a callback, normalizing WeCom's
// "stream" and "markdown" quoted bot-reply shapes into Text.
type QuoteBlock struct {
	MsgType string        `json:"msgtype"`
	Text    *TextPayload  `json:"text,omitempty"`
	Voice   *VoicePayload `json:"voice,omitempty"`
	Image   *MediaPayload `json:"image,omitempty"`
	File    *MediaPayload `json:"file,omitempty"`
	Mixed   *MixedBlock   `json:"mixed,omitempty"`
}

func (q *QuoteBlock) UnmarshalJSON(raw []byte) error {
	type alias QuoteBlock
	var wire struct {
		alias
		Stream   *TextPayload `json:"stream,omitempty"`
		Markdown *TextPayload `json:"markdown,omitempty"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*q = QuoteBlock(wire.alias)
	switch q.MsgType {
	case "stream":
		if wire.Stream != nil {
			q.MsgType = "text"
			q.Text = wire.Stream
		}
	case "markdown":
		if wire.Markdown != nil {
			q.MsgType = "text"
			q.Text = wire.Markdown
		}
	}
	return nil
}

type MsgCallbackBody struct {
	MsgID      string `json:"msgid"`
	AibotID    string `json:"aibotid"`
	ChatID     string `json:"chatid"`
	ChatType   string `json:"chattype"` // "single" or "group"
	CreateTime int64  `json:"create_time"`
	From       struct {
		UserID string `json:"userid"`
	} `json:"from"`
	MsgType string        `json:"msgtype"` // text | voice | image | file | mixed
	Text    TextPayload   `json:"text"`
	Voice   VoicePayload  `json:"voice"`
	Image   *MediaPayload `json:"image,omitempty"`
	File    *MediaPayload `json:"file,omitempty"`
	Mixed   *MixedBlock   `json:"mixed,omitempty"`
	Quote   *QuoteBlock   `json:"quote,omitempty"`
}

type FeedbackEventData struct {
	ID                   string `json:"id"`
	Type                 int    `json:"type"` // 1=like, 2=dislike, 3=cancel
	Content              string `json:"content,omitempty"`
	InaccurateReasonList []int  `json:"inaccurate_reason_list,omitempty"`
}

type EventCallbackBody struct {
	MsgID      string `json:"msgid"`
	AibotID    string `json:"aibotid"`
	ChatID     string `json:"chatid"`
	ChatType   string `json:"chattype"`
	CreateTime int64  `json:"create_time"`
	MsgType    string `json:"msgtype"`
	From       struct {
		UserID string `json:"userid"`
	} `json:"from"`
	Event struct {
		EventType     string             `json:"eventtype"`
		EventKey      string             `json:"event_key,omitempty"`
		TaskID        string             `json:"task_id,omitempty"`
		FeedbackEvent *FeedbackEventData `json:"feedback_event,omitempty"`
	} `json:"event"`
}

type ReplyContext struct {
	subscription uint64 // Connection that delivered this callback. Zero in standalone transports.
	statusOnly   bool   // best-effort status seal, never a final answer
	ReqID        string
	ChatID       string
	ChatType     string
	UserID       string
}

// WeCom addresses private messages by userid and groups by chatid. These
// identifiers are independent. Use separate namespaces for storage, ordering
// and quotas, while keeping the original destination in ReplyContext.
func (r ReplyContext) conversationID() string {
	if r.ChatType == "single" {
		return "~dm~" + r.UserID
	}
	if strings.HasPrefix(r.ChatID, "~") {
		return "~" + r.ChatID
	}
	return r.ChatID
}

type MediaAttachment struct {
	Kind      string // "image" or "file"
	FileName  string
	MimeType  string
	Data      []byte
	FromQuote bool
}

type IncomingMessage struct {
	media       []mediaRef
	release     func()
	BotName     string
	BotID       string
	MsgID       string
	ChatID      string // internal conversation key; use ReplyCtx for delivery
	ChatType    string // "single" or "group"
	UserID      string
	Text        string
	RawText     string
	MentionOnly bool // group text containing only the bot mention
	QuoteText   string
	HasQuote    bool
	FromVoice   bool
	CreateTime  int64
	Images      []MediaAttachment
	Files       []MediaAttachment
	ReplyCtx    ReplyContext
}

type FeedbackEvent struct {
	BotName    string
	MsgID      string
	ChatID     string
	ChatType   string
	Voter      string
	StreamID   string
	Rating     int // 1=like, 2=dislike, 3=cancel
	Reasons    []int
	Comment    string
	CreateTime int64
}

type EnterChatEvent struct {
	BotName    string
	BotID      string
	MsgID      string
	ChatID     string // internal conversation key; use ReplyCtx for delivery
	ChatType   string // "single" or "group"
	UserID     string
	CreateTime int64
	ReplyCtx   ReplyContext
}

// Admitted releases the next callback from this sender once FIFO order is established.
func (m *IncomingMessage) Admitted() {
	if m.release != nil {
		m.release()
	}
}
func (m *IncomingMessage) HasMedia() bool { return len(m.media)+len(m.Images)+len(m.Files) > 0 }
