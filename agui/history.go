package agui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/session"
)

// HistoryPage 是一页历史，可直接 JSON 编码给前端；Before 原样带回取更早的一页。
type HistoryPage struct {
	Messages []Message `json:"messages"`
	Before   string    `json:"before,omitempty"`
	More     bool      `json:"more"`
}

// History 从 h 取 before 之前最多 limit 条原始消息，转成 AG-UI 消息；一条原始消息可能对应多条 AG-UI 消息（思考、多个工具结果）。
func (c Codec) History(ctx context.Context, h session.History, sessionID, before string, limit int) (HistoryPage, error) {
	msgs, next, err := h.History(ctx, sessionID, before, limit)
	if err != nil {
		return HistoryPage{}, err
	}
	return HistoryPage{Messages: c.Messages(msgs), Before: next, More: next != ""}, nil
}

// Messages 把原始消息（不含摘要）转成 AG-UI 消息，id 的派生规则与流式事件一致。
func (c Codec) Messages(rows []loop.Msg) []Message {
	out := []Message{}
	for _, r := range rows {
		id := r.ID
		switch r.Role {
		case fantasy.MessageRoleUser:
			out = append(out, Message{ID: id, Role: "user", Content: c.userContent(r.Content)})
		case fantasy.MessageRoleAssistant:
			out = append(out, assistant(id, r.Content)...)
		case fantasy.MessageRoleTool:
			for _, p := range r.Content {
				if tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
					out = append(out, c.toolResult(loop.ToolResultID(id, tr.ToolCallID), tr))
				}
			}
		}
	}
	return out
}

// userContent 去掉时间标签，ExpandText 认出的文本换成它给的 part；只有文本时给字符串。
func (c Codec) userContent(parts []fantasy.MessagePart) any {
	var text strings.Builder
	var out []Part
	plain := true
	for _, p := range parts {
		if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			if loop.IsTimeTag(t.Text) {
				continue
			}
			if ps, ok := c.expand(t.Text); ok {
				for _, x := range ps {
					if x.Type == "text" {
						text.WriteString(x.Text)
					} else {
						plain = false
					}
				}
				out = append(out, ps...)
				continue
			}
			text.WriteString(t.Text)
			out = append(out, Part{Type: "text", Text: t.Text})
		} else if f, ok := fantasy.AsMessagePart[fantasy.FilePart](p); ok {
			plain = false
			out = append(out, MediaPart(f.MediaType, f.Filename, &Source{Type: "data", Value: base64.StdEncoding.EncodeToString(f.Data), MimeType: f.MediaType}))
		}
	}
	if plain {
		return text.String()
	}
	return out
}

func assistant(id string, parts []fantasy.MessagePart) []Message {
	var out []Message
	a := Message{ID: id, Role: "assistant"}
	var text strings.Builder
	n := 0
	for _, p := range parts {
		if v, ok := fantasy.AsMessagePart[fantasy.ReasoningPart](p); ok {
			if v.Text != "" {
				out = append(out, Message{ID: loop.ReasoningID(id, n), Role: "reasoning", Content: v.Text})
			}
			n++
		} else if v, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			text.WriteString(v.Text)
		} else if v, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](p); ok {
			a.ToolCalls = append(a.ToolCalls, ToolCall{ID: v.ToolCallID, Type: "function", Function: Function{Name: v.ToolName, Arguments: v.Input}})
		}
	}
	if text.Len() > 0 {
		a.Content = text.String()
	}
	if a.Content != nil || len(a.ToolCalls) > 0 {
		out = append(out, a)
	}
	return out
}

func (c Codec) toolResult(id string, tr fantasy.ToolResultPart) Message {
	m := Message{ID: id, Role: "tool", ToolCallID: tr.ToolCallID, Content: "", Metadata: c.toolMetadata(loop.IsErrorResult(tr.Output), tr.ClientMetadata)}
	if o, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](tr.Output); ok {
		m.Content = o.Text
	} else if o, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](tr.Output); ok {
		if o.Error != nil {
			m.Error = o.Error.Error()
		}
		m.Content = m.Error
	} else if o, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](tr.Output); ok {
		var parts []Part
		if o.Text != "" {
			parts = append(parts, Part{Type: "text", Text: o.Text})
		}
		m.Content = append(parts, Part{Type: "image", Source: &Source{Type: "data", Value: o.Data, MimeType: o.MediaType}})
	}
	return m
}

// toolMetadata 是工具结果的 metadata：出错标 isError，工具自己的 ClientMetadata（JSON 对象）放在 Namespace 下。历史与事件共用。
func (c Codec) toolMetadata(isError bool, client string) map[string]any {
	md := map[string]any{}
	if isError {
		md["isError"] = true
	}
	var obj map[string]any
	if client != "" && json.Unmarshal([]byte(client), &obj) == nil && len(obj) > 0 {
		md[c.namespace()] = obj
	}
	if len(md) == 0 {
		return nil
	}
	return md
}
