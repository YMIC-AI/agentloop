package agui

import (
	"encoding/json"
	"strings"
)

// Message 是 AG-UI 消息，历史接口给出。
type Message struct {
	ID         string         `json:"id"`
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"` // string 或 []Part；user、tool、reasoning 必填
	ToolCalls  []ToolCall     `json:"toolCalls,omitempty"`
	ToolCallID string         `json:"toolCallId,omitempty"`
	Error      string         `json:"error,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Part struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	Source   *Source        `json:"source,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type Source struct {
	Type     string `json:"type"`
	Value    string `json:"value"`
	MimeType string `json:"mimeType,omitempty"`
}

// MediaPart 按 MIME 类型生成 image/audio/video/document part，name 放进 metadata.filename。
func MediaPart(mediaType, name string, src *Source) Part {
	typ := "document"
	for _, t := range []string{"image", "audio", "video"} {
		if strings.HasPrefix(mediaType, t+"/") {
			typ = t
		}
	}
	part := Part{Type: typ, Source: src}
	if name != "" {
		part.Metadata = map[string]any{"filename": name}
	}
	return part
}

// RunAgentInput 只解码用得到的字段，其余（context、state、forwardedProps）忽略。
type RunAgentInput struct {
	ThreadID string         `json:"threadId"`
	RunID    string         `json:"runId"`
	Messages []InputMessage `json:"messages"`
	Tools    []Tool         `json:"tools"`
}

type InputMessage struct {
	ID         string          `json:"id"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	Error      string          `json:"error"`
}

// Tool 是调用方自己执行的工具，parameters 为 JSON Schema object。
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}
