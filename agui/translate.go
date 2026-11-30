package agui

import (
	"strings"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/session"
)

// Translator 把一个会话的事件流翻译成 AG-UI 事件，每条连接一个，不并发调用。
// 只发见过开头的消息与工具调用（中途接上的整条不发，要看就拉历史），Run 结束前补齐 END，Known 登记过的用户消息不回显。
type Translator struct {
	ThreadID string
	codec    Codec

	known map[string]bool
	run   string
	text  map[string]bool
	// reasoning 的值表示 START 是否已发：模型常发空的思考段，有内容才开。
	reasoning map[string]bool
	// calls 的值表示调用是否还开着，结束了的留着等结果。
	calls map[string]bool
}

func (c Codec) NewTranslator(threadID string) *Translator {
	return &Translator{ThreadID: threadID, codec: c, known: map[string]bool{}}
}

// Known 登记客户端自己发的消息 id，之后不再回显。
func (t *Translator) Known(ids ...string) {
	for _, id := range ids {
		t.known[id] = true
	}
}

// InRun 报告是否在一个 Run 里（发了 RUN_STARTED 还没结束）。
func (t *Translator) InRun() bool { return t.run != "" }

func (t *Translator) start(run string) Event {
	t.run = run
	t.text, t.reasoning, t.calls = map[string]bool{}, map[string]bool{}, map[string]bool{}
	return RunStarted{ThreadID: t.ThreadID, RunID: run}
}

// closeAll 补齐还开着的消息与调用（取消、断流时 loop 已关，这里兜住丢事件的情况）。
func (t *Translator) closeAll() []Event {
	var out []Event
	for id, open := range t.calls {
		if open {
			out = append(out, ToolCallEnd{ToolCallID: id})
		}
	}
	for id, open := range t.reasoning {
		if open {
			out = append(out, ReasoningMessageEnd{MessageID: id}, ReasoningEnd{MessageID: id})
		}
	}
	for id := range t.text {
		out = append(out, TextMessageEnd{MessageID: id})
	}
	t.text, t.reasoning, t.calls = map[string]bool{}, map[string]bool{}, map[string]bool{}
	return out
}

func (t *Translator) finish(e session.Event) []Event {
	out := t.closeAll()
	t.run = ""
	u := usage(e)
	switch {
	case e.Error != "":
		return append(out, RunError{Code: "run_failed", Message: e.Error, Usage: u})
	case e.Canceled:
		return append(out, RunFinished{ThreadID: t.ThreadID, RunID: e.Run, Outcome: &Outcome{Type: "cancelled"}, Usage: u})
	}
	return append(out, RunFinished{ThreadID: t.ThreadID, RunID: e.Run, Usage: u})
}

// usage 换成 AG-UI 的口径：fantasy 的 input 不含缓存读写、output 已含思考；全为 0 即视为没报。
func usage(e session.Event) []Usage {
	u := e.Usage
	if u == nil || u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheCreationTokens == 0 {
		return nil
	}
	in := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
	return []Usage{{
		InputTokens: in, OutputTokens: u.OutputTokens, TotalTokens: in + u.OutputTokens,
		ReasoningTokens: u.ReasoningTokens, CachedInputTokens: u.CacheReadTokens, CacheWriteInputTokens: u.CacheCreationTokens,
		Provider: e.Provider, Model: e.Model,
	}}
}

// Translate 翻译一个会话事件；不属于任何 Run 的事件丢弃。
func (t *Translator) Translate(e session.Event) []Event {
	if e.Run == "" {
		return nil
	}
	var out []Event
	if e.Run != t.run {
		// 上一个 Run 的结束事件丢了（订阅方消费慢），先把它收掉。
		if t.run != "" {
			out = append(out, t.finish(session.Event{Run: t.run})...)
		}
		out = append(out, t.start(e.Run))
	} else if e.Type == session.EventRunStart {
		return nil
	}
	id := e.MessageID
	switch e.Type {
	case session.EventRunEnd:
		return append(out, t.finish(e)...)
	case session.EventUserMessage:
		if t.known[id] || e.Message == nil {
			break
		}
		t.known[id] = true
		out = append(out, TextMessageStart{MessageID: id, Role: "user"})
		if text := t.codec.text(*e.Message); text != "" {
			out = append(out, TextMessageContent{MessageID: id, Delta: text})
		}
		out = append(out, TextMessageEnd{MessageID: id})
	case loop.EventTextStart:
		if !t.text[id] {
			t.text[id] = true
			out = append(out, TextMessageStart{MessageID: id, Role: "assistant"})
		}
	case loop.EventTextDelta:
		if t.text[id] && e.Delta != "" {
			out = append(out, TextMessageContent{MessageID: id, Delta: e.Delta})
		}
	case loop.EventTextEnd:
		if t.text[id] {
			delete(t.text, id)
			out = append(out, TextMessageEnd{MessageID: id})
		}
	case loop.EventReasoningStart:
		if _, ok := t.reasoning[id]; !ok {
			t.reasoning[id] = false
		}
	case loop.EventReasoningDelta:
		open, ok := t.reasoning[id]
		if !ok || e.Delta == "" {
			break
		}
		if !open {
			t.reasoning[id] = true
			out = append(out, ReasoningStart{MessageID: id}, ReasoningMessageStart{MessageID: id, Role: "reasoning"})
		}
		out = append(out, ReasoningMessageContent{MessageID: id, Delta: e.Delta})
	case loop.EventReasoningEnd:
		if open := t.reasoning[id]; open {
			out = append(out, ReasoningMessageEnd{MessageID: id}, ReasoningEnd{MessageID: id})
		}
		delete(t.reasoning, id)
	case loop.EventToolCallStart:
		if _, ok := t.calls[e.ToolCallID]; !ok {
			t.calls[e.ToolCallID] = true
			out = append(out, ToolCallStart{ToolCallID: e.ToolCallID, ToolCallName: e.ToolName, ParentMessageID: id})
		}
	case loop.EventToolCallArgs:
		if t.calls[e.ToolCallID] {
			out = append(out, ToolCallArgs{ToolCallID: e.ToolCallID, Delta: e.Delta})
		}
	case loop.EventToolCallEnd:
		if t.calls[e.ToolCallID] {
			t.calls[e.ToolCallID] = false
			out = append(out, ToolCallEnd{ToolCallID: e.ToolCallID})
		}
	case loop.EventToolResult:
		open, ok := t.calls[e.ToolCallID]
		if !ok {
			break
		}
		if open {
			out = append(out, ToolCallEnd{ToolCallID: e.ToolCallID})
		}
		delete(t.calls, e.ToolCallID)
		out = append(out, ToolCallResult{MessageID: id, ToolCallID: e.ToolCallID, Content: e.Output, Role: "tool", Metadata: t.codec.toolMetadata(e.IsError, e.Metadata)})
	case loop.EventToolProgress:
		if _, ok := t.calls[e.ToolCallID]; !ok {
			break
		}
		out = append(out, ActivitySnapshot{MessageID: "progress-" + id, ActivityType: "tool_progress",
			Content: ToolProgress{ToolCallID: e.ToolCallID, ToolName: e.ToolName, Message: e.Text, Progress: e.Progress, Total: e.Total}})
	case loop.EventRetry:
		out = append(out, Custom{Name: t.codec.namespace() + ".retry", Value: map[string]any{"message": e.Text}})
	case session.EventCompacted:
		out = append(out, Custom{Name: t.codec.namespace() + ".compacted", Value: map[string]any{}})
	}
	return out
}

// text 拼出用户消息里要发的文本：去掉时间标签与 ExpandText 认出的部分；图片等附件只在历史里给。
func (c Codec) text(m fantasy.Message) string {
	var b strings.Builder
	for _, p := range m.Content {
		if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			if _, expanded := c.expand(t.Text); !loop.IsTimeTag(t.Text) && !expanded {
				b.WriteString(t.Text)
			}
		}
	}
	return b.String()
}
