package agui

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
)

const MaxClientTools = 64

var (
	ErrNoUserMessage = &InputError{"the last message must be a user or tool message"}
	idPattern        = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	toolPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// InputError 是客户端输入不合法，Msg 可原样回给客户端。
type InputError struct{ Msg string }

func (e *InputError) Error() string { return "agui: " + e.Msg }

// ValidID 判断客户端给的消息 id、runId 是否可用。
func ValidID(id string) bool { return idPattern.MatchString(id) }

// UserMessage 是一条待投递的用户消息：Parts 是文本，Files 是媒体，由调用方决定怎样交给模型（内联或存档后引用）。
type UserMessage struct {
	ID    string
	Parts []fantasy.MessagePart
	Files []Media
}

// Text 拼出文本 part，用来识别 /new 这类整条文本命令。
func (m UserMessage) Text() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// Media 是用户消息里的一个媒体：data 源填 Data，url 源填 URL（已经 Codec.AcceptURL 认可）。
type Media struct {
	Name      string
	MediaType string
	Data      []byte
	URL       string
}

// ToolResult 是调用方交回的一个工具结果；ID 是消息 id，不合法时为空。
type ToolResult struct {
	ID, ToolCallID string
	Output         fantasy.ToolResultOutputContent
}

func userTail(in []InputMessage) []InputMessage {
	i := len(in)
	for i > 0 && in[i-1].Role == "user" {
		i--
	}
	return in[i:]
}

// toolTail 是紧接在末尾用户消息之前的那段连续 tool 消息（调用方交回的工具结果）。
func toolTail(in []InputMessage) []InputMessage {
	in = in[:len(in)-len(userTail(in))]
	i := len(in)
	for i > 0 && in[i-1].Role == "tool" {
		i--
	}
	return in[i:]
}

// UserMessageIDs 是末尾那段连续用户消息的 id，不解析内容；投递前交给 Translator.Known，免得回显。
func (in RunAgentInput) UserMessageIDs() []string {
	var ids []string
	for _, m := range userTail(in.Messages) {
		ids = append(ids, m.ID)
	}
	return ids
}

// NewUserMessages 取末尾那段连续的用户消息，按序解析；id 沿用客户端给的。末尾是 tool 消息时为空。
func (c Codec) NewUserMessages(in []InputMessage) ([]UserMessage, error) {
	tail := userTail(in)
	if len(tail) == 0 && len(toolTail(in)) == 0 {
		return nil, ErrNoUserMessage
	}
	var out []UserMessage
	for _, m := range tail {
		if !ValidID(m.ID) {
			return nil, &InputError{fmt.Sprintf("bad message id %q", m.ID)}
		}
		parts, files, err := c.userParts(m.Content)
		if err != nil {
			return nil, &InputError{fmt.Sprintf("message %s: %v", m.ID, err)}
		}
		out = append(out, UserMessage{ID: m.ID, Parts: parts, Files: files})
	}
	return out, nil
}

// 媒体 part 的 source 为 data（内联 base64）或 url（经 AcceptURL 认可）；文件名取 metadata.filename。
func (c Codec) userParts(raw json.RawMessage) ([]fantasy.MessagePart, []Media, error) {
	limit := cmp.Or(c.MaxMedia, DefaultMaxMedia)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if strings.TrimSpace(s) == "" {
			return nil, nil, errors.New("empty content")
		}
		return []fantasy.MessagePart{fantasy.TextPart{Text: s}}, nil, nil
	}
	var parts []Part
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) == 0 {
		return nil, nil, errors.New("content must be a string or an array of parts")
	}
	var out []fantasy.MessagePart
	var files []Media
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, fantasy.TextPart{Text: p.Text})
			continue
		case "image", "audio", "video", "document":
		default:
			return nil, nil, fmt.Errorf("unsupported part %q", p.Type)
		}
		name, _ := p.Metadata["filename"].(string)
		switch src := p.Source; {
		case src == nil:
			return nil, nil, fmt.Errorf("%s part needs a source", p.Type)
		case src.Type == "data" && src.MimeType != "":
			b, err := base64.StdEncoding.DecodeString(src.Value)
			if err != nil {
				return nil, nil, fmt.Errorf("bad %s data", p.Type)
			}
			if len(b) > limit {
				return nil, nil, fmt.Errorf("%s larger than %d MB", p.Type, limit>>20)
			}
			files = append(files, Media{Name: name, MediaType: src.MimeType, Data: b})
		case src.Type == "url" && c.AcceptURL != nil && c.AcceptURL(src.Value):
			files = append(files, Media{Name: name, MediaType: src.MimeType, URL: src.Value})
		default:
			return nil, nil, fmt.Errorf("%s source must be data with a mimeType, or an accepted url", p.Type)
		}
	}
	if len(out) == 0 && len(files) == 0 {
		return nil, nil, errors.New("empty content")
	}
	return out, files, nil
}

// NewToolResults 取末尾用户消息之前的那段 tool 消息；error 非空即为出错结果。
func (c Codec) NewToolResults(in []InputMessage) ([]ToolResult, error) {
	var out []ToolResult
	seen := map[string]bool{}
	for _, m := range toolTail(in) {
		if m.ToolCallID == "" || seen[m.ToolCallID] {
			return nil, &InputError{fmt.Sprintf("tool message %s needs a unique toolCallId", m.ID)}
		}
		seen[m.ToolCallID] = true
		o, err := c.toolOutput(m.Content)
		if err != nil {
			return nil, &InputError{fmt.Sprintf("tool message %s: %v", m.ID, err)}
		}
		if m.Error != "" {
			msg := m.Error
			if t, ok := o.(fantasy.ToolResultOutputContentText); ok && t.Text != "" {
				msg = t.Text
			}
			o = fantasy.ToolResultOutputContentError{Error: errors.New(msg)}
		}
		r := ToolResult{ToolCallID: m.ToolCallID, Output: o}
		if ValidID(m.ID) {
			r.ID = m.ID
		}
		out = append(out, r)
	}
	return out, nil
}

// toolOutput 收字符串，或 text part 加至多一张 data 源图片的数组（与历史给出的形状一致）。
func (c Codec) toolOutput(raw json.RawMessage) (fantasy.ToolResultOutputContent, error) {
	limit := cmp.Or(c.MaxToolImage, DefaultMaxToolImage)
	var s string
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &s) == nil {
		return fantasy.ToolResultOutputContentText{Text: s}, nil
	}
	var parts []Part
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("content must be a string or an array of parts")
	}
	var text []string
	var media *fantasy.ToolResultOutputContentMedia
	for _, p := range parts {
		switch {
		case p.Type == "text":
			text = append(text, p.Text)
		case p.Type == "image" && media == nil && p.Source != nil && p.Source.Type == "data" && strings.HasPrefix(p.Source.MimeType, "image/"):
			b, err := base64.StdEncoding.DecodeString(p.Source.Value)
			if err != nil || len(b) > limit {
				return nil, fmt.Errorf("image must be base64 data of at most %d MB", limit>>20)
			}
			media = &fantasy.ToolResultOutputContentMedia{Data: p.Source.Value, MediaType: p.Source.MimeType}
		default:
			return nil, fmt.Errorf("unsupported part %q: only text parts and one image part with a data source", p.Type)
		}
	}
	if media != nil {
		media.Text = strings.Join(text, "\n")
		return *media, nil
	}
	return fantasy.ToolResultOutputContentText{Text: strings.Join(text, "\n")}, nil
}

// ClientTools 把 RunAgentInput.tools 转成 loop.ClientTool；名字须唯一、合乎模型接口的规则，parameters 须是 object schema。
func ClientTools(in []Tool) ([]fantasy.AgentTool, error) {
	if len(in) > MaxClientTools {
		return nil, &InputError{fmt.Sprintf("at most %d tools", MaxClientTools)}
	}
	var out []fantasy.AgentTool
	seen := map[string]bool{}
	for _, t := range in {
		if !toolPattern.MatchString(t.Name) || seen[t.Name] {
			return nil, &InputError{fmt.Sprintf("tool name %q must be unique and match ^[A-Za-z0-9_-]{1,64}$", t.Name)}
		}
		seen[t.Name] = true
		schema := map[string]any{"type": "object", "properties": map[string]any{}}
		if len(t.Parameters) > 0 && string(t.Parameters) != "null" {
			schema = nil
			if err := json.Unmarshal(t.Parameters, &schema); err != nil || schema == nil {
				return nil, &InputError{fmt.Sprintf("tool %s: parameters must be a JSON Schema object", t.Name)}
			}
			if typ, ok := schema["type"]; ok && typ != "object" {
				return nil, &InputError{fmt.Sprintf("tool %s: parameters must have type object", t.Name)}
			}
			schema["type"] = "object"
			if _, ok := schema["properties"]; !ok {
				schema["properties"] = map[string]any{}
			}
		}
		out = append(out, &loop.ClientTool{Name: t.Name, Description: t.Description, Schema: schema})
	}
	return out, nil
}
