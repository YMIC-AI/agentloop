package agui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/session"
)

func ev(run string, typ loop.EventType, f func(*session.Event)) session.Event {
	e := session.Event{Run: run, Event: loop.Event{Type: typ}}
	if f != nil {
		f(&e)
	}
	return e
}

func names(evs []Event) string {
	var b []string
	for _, e := range evs {
		b = append(b, string(e.Type()))
	}
	return strings.Join(b, ",")
}

// js 是事件的 JSON 形状，断言按线上看到的来。
func js(e Event) map[string]any {
	b, err := json.Marshal(e)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func jsAll(evs []Event) []map[string]any {
	out := make([]map[string]any, len(evs))
	for i, e := range evs {
		out[i] = js(e)
	}
	return out
}

func TestTranslator(t *testing.T) {
	tr := Codec{}.NewTranslator("t1")
	tr.Known("u1")
	msg := fantasy.NewUserMessage("hello")
	var out []Event
	for _, e := range []session.Event{
		ev("r1", session.EventRunStart, nil),
		ev("r1", session.EventUserMessage, func(e *session.Event) { e.MessageID, e.Message = "u1", &msg }),
		ev("r1", session.EventUserMessage, func(e *session.Event) { e.MessageID, e.Message = "u2", &msg }),
		ev("r1", loop.EventReasoningStart, func(e *session.Event) { e.MessageID = "a1-r0" }),
		ev("r1", loop.EventReasoningEnd, func(e *session.Event) { e.MessageID = "a1-r0" }),
		ev("r1", loop.EventTextStart, func(e *session.Event) { e.MessageID = "a1" }),
		ev("r1", loop.EventTextDelta, func(e *session.Event) { e.MessageID, e.Delta = "a1", "hi" }),
		ev("r1", loop.EventToolCallStart, func(e *session.Event) { e.MessageID, e.ToolCallID, e.ToolName = "a1", "c1", "echo" }),
		ev("r1", loop.EventToolResult, func(e *session.Event) {
			e.MessageID, e.ToolCallID, e.Output, e.Metadata = "a1t-c1", "c1", "ok", `{"k":1}`
		}),
		ev("r1", loop.EventRetry, nil),
		ev("", loop.EventTextDelta, func(e *session.Event) { e.MessageID, e.Delta = "x", "lost" }),
		ev("r1", session.EventRunEnd, func(e *session.Event) { e.Usage = &fantasy.Usage{InputTokens: 3, CacheReadTokens: 7, OutputTokens: 2} }),
	} {
		out = append(out, tr.Translate(e)...)
	}
	// u1 自己发的不回显；空思考不发；结果前补调用的 END；Run 结束补齐文本 END。
	want := "RUN_STARTED,TEXT_MESSAGE_START,TEXT_MESSAGE_CONTENT,TEXT_MESSAGE_END," +
		"TEXT_MESSAGE_START,TEXT_MESSAGE_CONTENT,TOOL_CALL_START,TOOL_CALL_END,TOOL_CALL_RESULT,CUSTOM," +
		"TEXT_MESSAGE_END,RUN_FINISHED"
	if got := names(out); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	m := jsAll(out)
	if r := m[8]; r["type"] != "TOOL_CALL_RESULT" || r["metadata"].(map[string]any)["agentloop"].(map[string]any)["k"] != 1.0 {
		t.Fatalf("tool result %v", r)
	}
	if m[1]["messageId"] != "u2" || m[1]["role"] != "user" {
		t.Fatalf("user message %v", m[1])
	}
	if m[0]["protocolVersion"] != ProtocolVersion || m[0]["threadId"] != "t1" || m[0]["runId"] != "r1" {
		t.Fatalf("run started %v", m[0])
	}
	// 没报的分项（思考、缓存写入）不发 0。
	if u := m[len(m)-1]["usage"].([]any)[0].(map[string]any); u["inputTokens"] != 10.0 || u["totalTokens"] != 12.0 ||
		u["cachedInputTokens"] != 7.0 || u["reasoningTokens"] != nil || u["cacheWriteInputTokens"] != nil || u["provider"] != nil {
		t.Fatalf("usage %v", u)
	}
	if tr.InRun() {
		t.Fatal("still in run")
	}

	// 中途接上的文本、思考、调用与没见过调用的结果都不发；上一个 Run 没收到结束就来了新 Run：先收掉旧的；
	// 取消与失败也带 usage。
	out = nil
	for _, e := range []session.Event{
		ev("r2", loop.EventTextDelta, func(e *session.Event) { e.MessageID, e.Delta = "a1", "mid" }),
		ev("r2", loop.EventTextEnd, func(e *session.Event) { e.MessageID = "a1" }),
		ev("r2", loop.EventReasoningDelta, func(e *session.Event) { e.MessageID, e.Delta = "a1-r1", "mid" }),
		ev("r2", loop.EventToolCallArgs, func(e *session.Event) { e.ToolCallID, e.Delta = "c0", "{}" }),
		ev("r2", loop.EventToolProgress, func(e *session.Event) { e.ToolCallID = "c0" }),
		ev("r2", loop.EventToolResult, func(e *session.Event) { e.MessageID, e.ToolCallID = "a1t-c0", "c0" }),
		ev("r2", loop.EventReasoningStart, func(e *session.Event) { e.MessageID = "a2-r0" }),
		ev("r2", loop.EventReasoningDelta, func(e *session.Event) { e.MessageID, e.Delta = "a2-r0", "th" }),
		ev("r2", loop.EventTextStart, func(e *session.Event) { e.MessageID = "a2" }),
		ev("r2", loop.EventTextDelta, func(e *session.Event) { e.MessageID, e.Delta = "a2", "new" }),
		ev("r3", loop.EventStepStart, nil),
		ev("r3", session.EventRunEnd, func(e *session.Event) { e.Canceled = true }),
		ev("r4", session.EventRunStart, nil),
		ev("r4", loop.EventTextDelta, func(e *session.Event) { e.MessageID, e.Delta, e.Gap = "a3", "x", true }),
		ev("r4", session.EventRunEnd, func(e *session.Event) {
			e.Error, e.Usage, e.Provider, e.Model = "boom", &fantasy.Usage{InputTokens: 1, OutputTokens: 1}, "openai", "m"
		}),
	} {
		out = append(out, tr.Translate(e)...)
	}
	want = "RUN_STARTED,REASONING_START,REASONING_MESSAGE_START,REASONING_MESSAGE_CONTENT,TEXT_MESSAGE_START,TEXT_MESSAGE_CONTENT," +
		"REASONING_MESSAGE_END,REASONING_END,TEXT_MESSAGE_END,RUN_FINISHED," +
		"RUN_STARTED,RUN_FINISHED,RUN_STARTED,RUN_ERROR"
	if got := names(out); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	m = jsAll(out)
	last := m[len(m)-1]
	if m[5]["messageId"] != "a2" || m[11]["outcome"].(map[string]any)["type"] != "cancelled" || last["code"] != "run_failed" || last["message"] != "boom" {
		t.Fatalf("events %v", m)
	}
	if u := last["usage"].([]any)[0].(map[string]any); u["provider"] != "openai" || u["model"] != "m" || u["totalTokens"] != 2.0 {
		t.Fatalf("usage %v", u)
	}
}

func TestMessages(t *testing.T) {
	rows := []loop.Msg{
		{ID: "u1", Message: fantasy.NewUserMessage("q")},
		{ID: "a1", Message: fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
			fantasy.ReasoningPart{Text: ""},
			fantasy.ReasoningPart{Text: "think"},
			fantasy.TextPart{Text: "ans"},
			fantasy.ToolCallPart{ToolCallID: "c1", ToolName: "echo", Input: `{}`},
		}}},
		{ID: "t1", Message: fantasy.Message{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
			fantasy.ToolResultPart{ToolCallID: "c1", Output: fantasy.ToolResultOutputContentError{Error: errString("bad")}, ClientMetadata: `{"codex":{"steps":["ran: ls"]}}`},
		}}},
		{ID: "u0", Message: fantasy.NewUserMessage("old")},
	}
	var got []string
	for _, m := range (Codec{}).Messages(rows) {
		got = append(got, m.ID+":"+m.Role)
	}
	want := "u1:user,a1-r1:reasoning,a1:assistant," + loop.ToolResultID("t1", "c1") + ":tool,u0:user"
	if strings.Join(got, ",") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(got, ","), want)
	}
	c := Codec{Namespace: "acme"}
	if m := c.Messages(rows)[3]; m.Error == "" || m.ToolCallID != "c1" || m.Metadata["isError"] != true || m.Metadata["acme"].(map[string]any)["codex"] == nil {
		t.Fatalf("tool %+v", m)
	}

	c.ExpandText = attachments
	u := c.Messages([]loop.Msg{{ID: "u2", Message: fantasy.Message{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{
		fantasy.TextPart{Text: "看"},
		fantasy.FilePart{Filename: "a.png", Data: []byte("hi"), MediaType: "image/png"},
		fantasy.TextPart{Text: "<att>/up/r.pdf</att>"},
	}}}})[0]
	parts, _ := u.Content.([]Part)
	if len(parts) != 3 || parts[0].Text != "看" || parts[1].Type != "image" || parts[1].Source.Type != "data" ||
		parts[2].Type != "document" || parts[2].Source.Value != "/up/r.pdf" || parts[2].Metadata["filename"] != "r.pdf" {
		t.Fatalf("user %+v", u.Content)
	}
	if text := c.text(fantasy.Message{Content: []fantasy.MessagePart{fantasy.TextPart{Text: "看"}, fantasy.TextPart{Text: "<att>/up/r.pdf</att>"}}}); text != "看" {
		t.Fatalf("text %q", text)
	}
}

func attachments(s string) ([]Part, bool) {
	p, ok := strings.CutPrefix(s, "<att>")
	if p, ok2 := strings.CutSuffix(p, "</att>"); ok && ok2 {
		return []Part{MediaPart("application/pdf", p[strings.LastIndex(p, "/")+1:], &Source{Type: "url", Value: p})}, true
	}
	return nil, false
}

type errString string

func (e errString) Error() string { return string(e) }

func TestNewUserMessages(t *testing.T) {
	in := []InputMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`[
		{"type":"text","text":"看看"},
		{"type":"image","source":{"type":"data","value":"aGk=","mimeType":"image/png"},"metadata":{"filename":"a.png"}},
		{"type":"document","source":{"type":"url","value":"/work/uploads/20261109-153012-0a1b2c3d/r.pdf"}}
	]`)}}
	c := Codec{AcceptURL: func(u string) bool { return strings.HasPrefix(u, "/work/uploads/") }}
	msgs, err := c.NewUserMessages(in)
	if err != nil || len(msgs) != 1 || len(msgs[0].Parts) != 1 || len(msgs[0].Files) != 2 {
		t.Fatal(msgs, err)
	}
	if f := msgs[0].Files[0]; f.Name != "a.png" || string(f.Data) != "hi" || f.MediaType != "image/png" {
		t.Fatalf("data %+v", f)
	}
	if f := msgs[0].Files[1]; f.URL != "/work/uploads/20261109-153012-0a1b2c3d/r.pdf" || f.Data != nil {
		t.Fatalf("url %+v", f)
	}
	for _, bad := range []string{
		`[{"type":"document","source":{"type":"url","value":"https://x/a.pdf"}}]`,
		`[{"type":"document","source":{"type":"url","value":"/work/notes.md"}}]`,
		`[{"type":"image","source":{"type":"data","value":"aGk="}}]`,
		`[{"type":"image"}]`,
	} {
		if _, err := c.NewUserMessages([]InputMessage{{ID: "u1", Role: "user", Content: json.RawMessage(bad)}}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := (Codec{}).NewUserMessages(in); err == nil {
		t.Error("url source accepted without AcceptURL")
	}
}

func TestTimeTagHidden(t *testing.T) {
	msg := loop.StampUser(fantasy.NewUserMessage("q"), time.Now())
	if c := (Codec{}).Messages([]loop.Msg{{ID: "u1", Message: msg}})[0].Content; c != "q" {
		t.Fatalf("content %#v", c)
	}
	if text := (Codec{}).text(msg); text != "q" {
		t.Fatalf("text %q", text)
	}
}

func TestClientToolsAndResults(t *testing.T) {
	tools, err := ClientTools([]Tool{{Name: "a", Parameters: json.RawMessage(`{"properties":{"x":{"type":"string"}},"required":["x"]}`)}, {Name: "b"}})
	if err != nil || len(tools) != 2 || tools[0].Info().Required[0] != "x" {
		t.Fatalf("%v %v", tools, err)
	}
	for _, bad := range [][]Tool{{{Name: "a b"}}, {{Name: "a"}, {Name: "a"}}, {{Name: "a", Parameters: json.RawMessage(`{"type":"string"}`)}}, {{Name: "a", Parameters: json.RawMessage(`[]`)}}} {
		if _, err := ClientTools(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	msgs := []InputMessage{
		{ID: "u0", Role: "user", Content: json.RawMessage(`"q"`)},
		{ID: "a0", Role: "assistant"},
		{ID: "t1", Role: "tool", ToolCallID: "c1", Content: json.RawMessage(`"ok"`)},
		{ID: "bad id", Role: "tool", ToolCallID: "c2", Error: "boom"},
		{ID: "u1", Role: "user", Content: json.RawMessage(`"more"`)},
	}
	rs, err := (Codec{}).NewToolResults(msgs)
	if err != nil || len(rs) != 2 || rs[0].ID != "t1" || rs[0].Output != (fantasy.ToolResultOutputContentText{Text: "ok"}) || rs[1].ID != "" {
		t.Fatalf("%+v %v", rs, err)
	}
	if e, ok := rs[1].Output.(fantasy.ToolResultOutputContentError); !ok || e.Error.Error() != "boom" {
		t.Fatalf("error result %+v", rs[1].Output)
	}
	parts := json.RawMessage(`[{"type":"text","text":"a"},{"type":"image","source":{"type":"data","value":"aGk=","mimeType":"image/png"}},{"type":"text","text":"b"}]`)
	rs, err = (Codec{}).NewToolResults([]InputMessage{{ID: "t", Role: "tool", ToolCallID: "c", Content: parts}})
	if err != nil || rs[0].Output != (fantasy.ToolResultOutputContentMedia{Data: "aGk=", MediaType: "image/png", Text: "a\nb"}) {
		t.Fatalf("parts %+v %v", rs, err)
	}
	for _, bad := range []string{`[{"type":"audio","source":{"type":"data","value":"aGk=","mimeType":"audio/wav"}}]`, `[{"type":"image","source":{"type":"url","value":"x"}}]`, `{}`} {
		if _, err := (Codec{}).NewToolResults([]InputMessage{{ID: "t", Role: "tool", ToolCallID: "c", Content: json.RawMessage(bad)}}); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if us, err := (Codec{}).NewUserMessages(msgs[:4]); err != nil || len(us) != 0 {
		t.Fatalf("tool tail: %v %v", us, err)
	}
	if _, err := (Codec{}).NewUserMessages(msgs[:2]); err != ErrNoUserMessage {
		t.Fatalf("assistant tail: %v", err)
	}
	if _, err := (Codec{}).NewToolResults(append(msgs[:2:2], InputMessage{ID: "t", Role: "tool", Content: json.RawMessage(`"x"`)})); err == nil {
		t.Fatal("missing toolCallId accepted")
	}
}
