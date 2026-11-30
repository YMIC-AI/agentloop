package loop

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"charm.land/fantasy"
)

type EventType string

// 事件与 AG-UI 一一对应（翻译在 agui 包）；MessageID 在落库前就定下，与落库的 Msg.ID 一致。
const (
	EventStepStart      EventType = "step_start"
	EventTextStart      EventType = "text_start"
	EventTextDelta      EventType = "text_delta"
	EventTextEnd        EventType = "text_end"
	EventReasoningStart EventType = "reasoning_start"
	EventReasoningDelta EventType = "reasoning_delta"
	EventReasoningEnd   EventType = "reasoning_end"
	EventToolCallStart  EventType = "tool_call_start" // MessageID 是所属 assistant 消息
	EventToolCallArgs   EventType = "tool_call_args"
	EventToolCallEnd    EventType = "tool_call_end"
	EventToolResult     EventType = "tool_result" // MessageID 是这条结果的 id：<tool 行 id>-<ToolCallID>
	EventToolProgress   EventType = "tool_progress"
	EventRetry          EventType = "retry"
	EventStale          EventType = "stale" // 已流出的内容与落库的不一致（参数被修复、调用被丢弃），前端以历史为准
)

type Event struct {
	Type       EventType `json:"type"`
	MessageID  string    `json:"message_id,omitempty"`
	Delta      string    `json:"delta,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
	ToolName   string    `json:"tool_name,omitempty"`
	Output     string    `json:"output,omitempty"`
	IsError    bool      `json:"is_error,omitempty"`
	Text       string    `json:"text,omitempty"` // tool_progress 的说明、retry 的错误
	Progress   float64   `json:"progress,omitempty"`
	Total      float64   `json:"total,omitempty"`
	Metadata   string    `json:"metadata,omitempty"` // tool_result 的 ClientMetadata（工具自己的 JSON，不发给模型）
}

// Msg 是带 id 的消息，id 在会话内唯一。
type Msg struct {
	ID string
	// Sender 是用户消息实际由谁发来，由调用方定义，只落库，loop 不用。
	Sender string
	fantasy.Message
}

func NewID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// TextOf 拼出消息里的文本 part，去掉首尾空白。
func TextOf(m fantasy.Message) string {
	var b strings.Builder
	for _, p := range m.Content {
		if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			b.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func ReasoningID(messageID string, n int) string { return fmt.Sprintf("%s-r%d", messageID, n) }

func ToolResultID(rowID, toolCallID string) string { return rowID + "-" + toolCallID }

type streamResult struct {
	content []fantasy.Content
	calls   []rawCall
	usage   fantasy.Usage
	finish  fantasy.FinishReason
	args    map[string]string // 流出去的工具参数，用来判断落库的是否与之一致
}

type rawCall struct {
	at   int // 在 content 中的插入位置
	call fantasy.ToolCallContent
}

// consume 消费一次模型调用的流；文本整次调用是一条消息（id），思考每段一条，退出时把没关的全部关掉。
func consume(stream fantasy.StreamResponse, id string, emit func(Event)) (res streamResult, err error) {
	res.finish = fantasy.FinishReasonUnknown
	res.args = map[string]string{}
	text := map[string]string{}
	textOpen := false
	type reasoning struct {
		id   string
		text string
		meta fantasy.ProviderMetadata
	}
	think := map[string]reasoning{}
	nThink := 0
	openCalls := map[string]bool{}
	startCall := func(callID, name string) {
		res.args[callID] = ""
		openCalls[callID] = true
		emit(Event{Type: EventToolCallStart, MessageID: id, ToolCallID: callID, ToolName: name})
	}
	endCall := func(callID string) {
		if openCalls[callID] {
			delete(openCalls, callID)
			emit(Event{Type: EventToolCallEnd, ToolCallID: callID})
		}
	}
	// 流中途结束（取消、断流）时保留未闭合的文本与思考，取消时要落库。
	defer func() {
		for _, r := range think {
			res.content = append(res.content, fantasy.ReasoningContent{Text: r.text, ProviderMetadata: r.meta})
			emit(Event{Type: EventReasoningEnd, MessageID: r.id})
		}
		for _, t := range text {
			res.content = append(res.content, fantasy.TextContent{Text: t})
		}
		for c := range openCalls {
			endCall(c)
		}
		if textOpen {
			emit(Event{Type: EventTextEnd, MessageID: id})
		}
	}()

	for p := range stream {
		switch p.Type {
		case fantasy.StreamPartTypeTextStart:
			text[p.ID] = ""
			if !textOpen {
				textOpen = true
				emit(Event{Type: EventTextStart, MessageID: id})
			}
		case fantasy.StreamPartTypeTextDelta:
			if _, ok := text[p.ID]; ok {
				text[p.ID] += p.Delta
				if p.Delta != "" {
					emit(Event{Type: EventTextDelta, MessageID: id, Delta: p.Delta})
				}
			}
		case fantasy.StreamPartTypeTextEnd:
			if t, ok := text[p.ID]; ok {
				res.content = append(res.content, fantasy.TextContent{Text: t, ProviderMetadata: p.ProviderMetadata})
				delete(text, p.ID)
			}
		case fantasy.StreamPartTypeReasoningStart:
			r := reasoning{id: ReasoningID(id, nThink), text: p.Delta, meta: p.ProviderMetadata}
			nThink++
			think[p.ID] = r
			emit(Event{Type: EventReasoningStart, MessageID: r.id})
			if p.Delta != "" {
				emit(Event{Type: EventReasoningDelta, MessageID: r.id, Delta: p.Delta})
			}
		case fantasy.StreamPartTypeReasoningDelta:
			if r, ok := think[p.ID]; ok {
				r.text += p.Delta
				if p.ProviderMetadata != nil {
					r.meta = p.ProviderMetadata
				}
				think[p.ID] = r
				if p.Delta != "" {
					emit(Event{Type: EventReasoningDelta, MessageID: r.id, Delta: p.Delta})
				}
			}
		case fantasy.StreamPartTypeReasoningEnd:
			if r, ok := think[p.ID]; ok {
				if p.ProviderMetadata != nil {
					r.meta = p.ProviderMetadata
				}
				res.content = append(res.content, fantasy.ReasoningContent{Text: r.text, ProviderMetadata: r.meta})
				delete(think, p.ID)
				emit(Event{Type: EventReasoningEnd, MessageID: r.id})
			}
		case fantasy.StreamPartTypeToolInputStart:
			if _, seen := res.args[p.ID]; !seen {
				startCall(p.ID, p.ToolCallName)
			}
		case fantasy.StreamPartTypeToolInputDelta:
			if openCalls[p.ID] && p.Delta != "" {
				res.args[p.ID] += p.Delta
				emit(Event{Type: EventToolCallArgs, ToolCallID: p.ID, Delta: p.Delta})
			}
		case fantasy.StreamPartTypeToolInputEnd:
			endCall(p.ID)
		case fantasy.StreamPartTypeToolCall:
			if _, seen := res.args[p.ID]; !seen {
				startCall(p.ID, p.ToolCallName)
				if p.ToolCallInput != "" {
					res.args[p.ID] = p.ToolCallInput
					emit(Event{Type: EventToolCallArgs, ToolCallID: p.ID, Delta: p.ToolCallInput})
				}
			}
			endCall(p.ID)
			// 等 finish reason 确定后再校验、派发，避免执行被截断的参数（上游 CHARM-2020）。
			res.calls = append(res.calls, rawCall{at: len(res.content), call: fantasy.ToolCallContent{
				ToolCallID:       p.ID,
				ToolName:         p.ToolCallName,
				Input:            p.ToolCallInput,
				ProviderExecuted: p.ProviderExecuted,
				ProviderMetadata: p.ProviderMetadata,
			}})
		case fantasy.StreamPartTypeToolResult:
			if p.ProviderExecuted {
				res.content = append(res.content, fantasy.ToolResultContent{
					ToolCallID:       p.ID,
					ToolName:         p.ToolCallName,
					ProviderExecuted: true,
					ProviderMetadata: p.ProviderMetadata,
				})
			}
		case fantasy.StreamPartTypeFinish:
			res.usage = p.Usage
			res.finish = p.FinishReason
		case fantasy.StreamPartTypeError:
			return res, p.Error
		}
	}
	return res, nil
}

// finalize 把工具调用按流中顺序插回 content，返回要执行的调用与不执行、只补错误结果的调用（原样落库，不修复）。
// 只有 tool_calls 轮执行；vLLM/SGLang 偶尔带着 tool_calls 却报 stop，按 tool 轮处理，与 fantasy 非流式路径一致。
func (sr *streamResult) finalize(ts toolSet, block bool) (dispatch, notRun []fantasy.ToolCallContent) {
	exec := !block && (sr.finish == fantasy.FinishReasonToolCalls || sr.finish == fantasy.FinishReasonStop)
	for i, rc := range sr.calls {
		call := rc.call
		switch {
		case call.ProviderExecuted:
		case !exec:
			notRun = append(notRun, call)
		default:
			call = validateAndRepair(call, ts)
			dispatch = append(dispatch, call)
		}
		at := rc.at + i
		sr.content = append(sr.content, nil)
		copy(sr.content[at+1:], sr.content[at:])
		sr.content[at] = call
	}
	return dispatch, notRun
}

func assistantMessage(content []fantasy.Content) (fantasy.Message, bool) {
	var parts []fantasy.MessagePart
	for _, c := range content {
		switch v := c.(type) {
		case fantasy.TextContent:
			parts = append(parts, fantasy.TextPart{Text: v.Text, ProviderOptions: fantasy.ProviderOptions(v.ProviderMetadata)})
		case fantasy.ReasoningContent:
			parts = append(parts, fantasy.ReasoningPart{Text: v.Text, ProviderOptions: fantasy.ProviderOptions(v.ProviderMetadata)})
		case fantasy.ToolCallContent:
			parts = append(parts, fantasy.ToolCallPart{
				ToolCallID:       v.ToolCallID,
				ToolName:         v.ToolName,
				Input:            v.Input,
				ProviderExecuted: v.ProviderExecuted,
				ProviderOptions:  fantasy.ProviderOptions(v.ProviderMetadata),
			})
		case fantasy.ToolResultContent:
			parts = append(parts, toolResultPart(v))
		}
	}
	return fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts}, len(parts) > 0
}

// stale 判断流出去的工具调用与落库的是否不一致：被截断丢弃或参数被修复过。在 finalize 之后调用。
func (sr *streamResult) stale() bool {
	n := 0
	for _, c := range sr.content {
		if call, ok := c.(fantasy.ToolCallContent); ok {
			n++
			if a, ok := sr.args[call.ToolCallID]; !ok || a != call.Input {
				return true
			}
		}
	}
	return n != len(sr.args)
}
