package agui

import "encoding/json"

// EventType 是 AG-UI 事件的 type 字段。
type EventType string

const (
	TypeRunStarted              EventType = "RUN_STARTED"
	TypeRunFinished             EventType = "RUN_FINISHED"
	TypeRunError                EventType = "RUN_ERROR"
	TypeTextMessageStart        EventType = "TEXT_MESSAGE_START"
	TypeTextMessageContent      EventType = "TEXT_MESSAGE_CONTENT"
	TypeTextMessageEnd          EventType = "TEXT_MESSAGE_END"
	TypeReasoningStart          EventType = "REASONING_START"
	TypeReasoningMessageStart   EventType = "REASONING_MESSAGE_START"
	TypeReasoningMessageContent EventType = "REASONING_MESSAGE_CONTENT"
	TypeReasoningMessageEnd     EventType = "REASONING_MESSAGE_END"
	TypeReasoningEnd            EventType = "REASONING_END"
	TypeToolCallStart           EventType = "TOOL_CALL_START"
	TypeToolCallArgs            EventType = "TOOL_CALL_ARGS"
	TypeToolCallEnd             EventType = "TOOL_CALL_END"
	TypeToolCallResult          EventType = "TOOL_CALL_RESULT"
	TypeActivitySnapshot        EventType = "ACTIVITY_SNAPSHOT"
	TypeCustom                  EventType = "CUSTOM"
)

// ProtocolVersion 是本库说的 AG-UI 版本，RUN_STARTED 上声明。
const ProtocolVersion = "1.0"

// Event 是一个 AG-UI 事件，JSON 编码时带上 type。
type Event interface {
	Type() EventType
}

// withType 把 type 字段拼到已编码的对象前面。
func withType(t EventType, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	head := `{"type":"` + string(t) + `"`
	if len(b) > 2 {
		head += ","
	}
	return append([]byte(head), b[1:]...), nil
}

type RunStarted struct {
	ThreadID        string `json:"threadId"`
	RunID           string `json:"runId"`
	ProtocolVersion string `json:"protocolVersion"` // 空即 ProtocolVersion
}

func (RunStarted) Type() EventType { return TypeRunStarted }
func (e RunStarted) MarshalJSON() ([]byte, error) {
	type t RunStarted
	if e.ProtocolVersion == "" {
		e.ProtocolVersion = ProtocolVersion
	}
	return withType(e.Type(), t(e))
}

type RunFinished struct {
	ThreadID string   `json:"threadId"`
	RunID    string   `json:"runId"`
	Outcome  *Outcome `json:"outcome,omitempty"`
	Usage    []Usage  `json:"usage,omitempty"`
}

// Outcome 只在 Run 被取消时给出，Type 为 "cancelled"。
type Outcome struct {
	Type string `json:"type"`
}

// Usage 的口径：InputTokens 含缓存读写，OutputTokens 含思考；分项为 0 即没报。
type Usage struct {
	InputTokens           int64  `json:"inputTokens"`
	OutputTokens          int64  `json:"outputTokens"`
	TotalTokens           int64  `json:"totalTokens"`
	ReasoningTokens       int64  `json:"reasoningTokens,omitempty"`
	CachedInputTokens     int64  `json:"cachedInputTokens,omitempty"`
	CacheWriteInputTokens int64  `json:"cacheWriteInputTokens,omitempty"`
	Provider              string `json:"provider,omitempty"`
	Model                 string `json:"model,omitempty"`
}

func (RunFinished) Type() EventType { return TypeRunFinished }
func (e RunFinished) MarshalJSON() ([]byte, error) {
	type t RunFinished
	return withType(e.Type(), t(e))
}

type RunError struct {
	Code    string  `json:"code,omitempty"`
	Message string  `json:"message"`
	Usage   []Usage `json:"usage,omitempty"`
}

func (RunError) Type() EventType { return TypeRunError }
func (e RunError) MarshalJSON() ([]byte, error) {
	type t RunError
	return withType(e.Type(), t(e))
}

type TextMessageStart struct {
	MessageID string `json:"messageId"`
	Role      string `json:"role"`
}

func (TextMessageStart) Type() EventType { return TypeTextMessageStart }
func (e TextMessageStart) MarshalJSON() ([]byte, error) {
	type t TextMessageStart
	return withType(e.Type(), t(e))
}

type TextMessageContent struct {
	MessageID string `json:"messageId"`
	Delta     string `json:"delta"`
}

func (TextMessageContent) Type() EventType { return TypeTextMessageContent }
func (e TextMessageContent) MarshalJSON() ([]byte, error) {
	type t TextMessageContent
	return withType(e.Type(), t(e))
}

type TextMessageEnd struct {
	MessageID string `json:"messageId"`
}

func (TextMessageEnd) Type() EventType { return TypeTextMessageEnd }
func (e TextMessageEnd) MarshalJSON() ([]byte, error) {
	type t TextMessageEnd
	return withType(e.Type(), t(e))
}

type ReasoningStart struct {
	MessageID string `json:"messageId"`
}

func (ReasoningStart) Type() EventType { return TypeReasoningStart }
func (e ReasoningStart) MarshalJSON() ([]byte, error) {
	type t ReasoningStart
	return withType(e.Type(), t(e))
}

type ReasoningMessageStart struct {
	MessageID string `json:"messageId"`
	Role      string `json:"role"`
}

func (ReasoningMessageStart) Type() EventType { return TypeReasoningMessageStart }
func (e ReasoningMessageStart) MarshalJSON() ([]byte, error) {
	type t ReasoningMessageStart
	return withType(e.Type(), t(e))
}

type ReasoningMessageContent struct {
	MessageID string `json:"messageId"`
	Delta     string `json:"delta"`
}

func (ReasoningMessageContent) Type() EventType { return TypeReasoningMessageContent }
func (e ReasoningMessageContent) MarshalJSON() ([]byte, error) {
	type t ReasoningMessageContent
	return withType(e.Type(), t(e))
}

type ReasoningMessageEnd struct {
	MessageID string `json:"messageId"`
}

func (ReasoningMessageEnd) Type() EventType { return TypeReasoningMessageEnd }
func (e ReasoningMessageEnd) MarshalJSON() ([]byte, error) {
	type t ReasoningMessageEnd
	return withType(e.Type(), t(e))
}

type ReasoningEnd struct {
	MessageID string `json:"messageId"`
}

func (ReasoningEnd) Type() EventType { return TypeReasoningEnd }
func (e ReasoningEnd) MarshalJSON() ([]byte, error) {
	type t ReasoningEnd
	return withType(e.Type(), t(e))
}

type ToolCallStart struct {
	ToolCallID      string `json:"toolCallId"`
	ToolCallName    string `json:"toolCallName"`
	ParentMessageID string `json:"parentMessageId,omitempty"`
}

func (ToolCallStart) Type() EventType { return TypeToolCallStart }
func (e ToolCallStart) MarshalJSON() ([]byte, error) {
	type t ToolCallStart
	return withType(e.Type(), t(e))
}

type ToolCallArgs struct {
	ToolCallID string `json:"toolCallId"`
	Delta      string `json:"delta"`
}

func (ToolCallArgs) Type() EventType { return TypeToolCallArgs }
func (e ToolCallArgs) MarshalJSON() ([]byte, error) {
	type t ToolCallArgs
	return withType(e.Type(), t(e))
}

type ToolCallEnd struct {
	ToolCallID string `json:"toolCallId"`
}

func (ToolCallEnd) Type() EventType { return TypeToolCallEnd }
func (e ToolCallEnd) MarshalJSON() ([]byte, error) {
	type t ToolCallEnd
	return withType(e.Type(), t(e))
}

type ToolCallResult struct {
	MessageID  string         `json:"messageId"`
	ToolCallID string         `json:"toolCallId"`
	Content    string         `json:"content"`
	Role       string         `json:"role"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

func (ToolCallResult) Type() EventType { return TypeToolCallResult }
func (e ToolCallResult) MarshalJSON() ([]byte, error) {
	type t ToolCallResult
	return withType(e.Type(), t(e))
}

type ActivitySnapshot struct {
	MessageID    string `json:"messageId"`
	ActivityType string `json:"activityType"`
	Content      any    `json:"content"`
}

func (ActivitySnapshot) Type() EventType { return TypeActivitySnapshot }
func (e ActivitySnapshot) MarshalJSON() ([]byte, error) {
	type t ActivitySnapshot
	return withType(e.Type(), t(e))
}

// ToolProgress 是 activityType 为 tool_progress 的 ACTIVITY_SNAPSHOT 的 content。
type ToolProgress struct {
	ToolCallID string  `json:"toolCallId"`
	ToolName   string  `json:"toolName"`
	Message    string  `json:"message"`
	Progress   float64 `json:"progress"`
	Total      float64 `json:"total,omitempty"`
}

type Custom struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

func (Custom) Type() EventType { return TypeCustom }
func (e Custom) MarshalJSON() ([]byte, error) {
	type t Custom
	return withType(e.Type(), t(e))
}
