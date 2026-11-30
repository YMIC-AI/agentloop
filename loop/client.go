package loop

import (
	"context"
	"errors"
	"maps"
	"time"

	"charm.land/fantasy"
)

var errClientTool = errors.New("loop: client tool is executed by the caller")

// ClientTool 是调用方自己执行的工具（AG-UI RunAgentInput.tools）：模型调用它时本轮结束，结果由调用方在下一次请求里交回。
type ClientTool struct {
	Name, Description string
	Schema            map[string]any // JSON Schema object
	opts              fantasy.ProviderOptions
}

func (t *ClientTool) Info() fantasy.ToolInfo {
	info := fantasy.ToolInfo{Name: t.Name, Description: t.Description, Parameters: map[string]any{}}
	if req, ok := t.Schema["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				info.Required = append(info.Required, s)
			}
		}
	}
	return info
}

func (t *ClientTool) InputSchema() map[string]any {
	if t.Schema == nil {
		return nil
	}
	return deepCopy(t.Schema).(map[string]any)
}

func (t *ClientTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.ToolResponse{}, errClientTool
}

func (t *ClientTool) ProviderOptions() fantasy.ProviderOptions     { return t.opts }
func (t *ClientTool) SetProviderOptions(o fantasy.ProviderOptions) { t.opts = o }

func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := maps.Clone(x)
		for k, e := range m {
			m[k] = deepCopy(e)
		}
		return m
	case []any:
		s := make([]any, len(x))
		for i, e := range x {
			s[i] = deepCopy(e)
		}
		return s
	}
	return v
}

func (ts toolSet) client(c fantasy.ToolCallContent) bool {
	_, ok := ts[c.ToolName].(*ClientTool)
	return ok && !c.Invalid
}

// ToolCalls 看会话末尾：pending 是最后一条 assistant 里还没有结果的调用（其后只有 tool 消息时才算），
// answered 是全部已有结果的调用。
func ToolCalls(msgs []fantasy.Message) (pending, answered map[string]bool) {
	pending, answered = map[string]bool{}, map[string]bool{}
	last := -1
	for i, m := range msgs {
		switch m.Role {
		case fantasy.MessageRoleAssistant:
			last = i
		case fantasy.MessageRoleTool:
			for _, p := range m.Content {
				if r, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
					answered[r.ToolCallID] = true
				}
			}
		default:
			last = -1
		}
	}
	if last < 0 {
		return pending, answered
	}
	got := map[string]bool{}
	for _, m := range msgs[last+1:] {
		for _, p := range m.Content {
			if r, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
				got[r.ToolCallID] = true
			}
		}
	}
	for _, p := range msgs[last].Content {
		if c, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](p); ok && !c.ProviderExecuted && !got[c.ToolCallID] {
			pending[c.ToolCallID] = true
		}
	}
	return pending, answered
}

// ClientResult 是调用方交回的一个工具结果，落库为一条 tool 消息；文本超限照样截断（不存档）。
func ClientResult(callID string, out fantasy.ToolResultOutputContent) fantasy.Message {
	clip := func(s string) string {
		if Oversized(s) {
			return Clip(s, "")
		}
		return s
	}
	switch o := out.(type) {
	case fantasy.ToolResultOutputContentText:
		o.Text = clip(o.Text)
		out = o
	case fantasy.ToolResultOutputContentError:
		out = fantasy.ToolResultOutputContentError{Error: errors.New(clip(o.Error.Error()))}
	case fantasy.ToolResultOutputContentMedia:
		o.Text = clip(o.Text)
		out = o
	}
	return toolMessage([]fantasy.ToolResultContent{{ToolCallID: callID, Result: out}})
}

// StampTool 给 tool 消息里的每个结果附上时刻，与服务端执行的结果一致。
func StampTool(m fantasy.Message, t time.Time) fantasy.Message {
	parts := make([]fantasy.MessagePart, len(m.Content))
	for i, p := range m.Content {
		parts[i] = p
		if r, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
			r.Output = stampResult(fantasy.ToolResultContent{Result: r.Output}, t).Result
			parts[i] = r
		}
	}
	m.Content = parts
	return m
}
