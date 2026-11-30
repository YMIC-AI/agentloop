package loop

import (
	"context"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
)

func weather() *ClientTool {
	return &ClientTool{Name: "weather", Description: "local weather", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"},
	}}
}

func TestClientToolEndsRunAndResumes(t *testing.T) {
	var n atomic.Int32
	calls := toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "echo", `{"msg":"hi"}`}, tc{"c2", "weather", `{"city":"wx"}`})
	m := &fakeModel{turns: []turn{
		// 超过压缩阈值也不压：调用还悬着。
		func(c fantasy.Call) []fantasy.StreamPart {
			parts := calls(c)
			parts[len(parts)-1].Usage = usage(950)
			return parts
		},
		text("sunny"),
	}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}, Compaction: &Compaction{ContextWindow: 1000, Summarize: summarizeTo("S", nil)}}
	j := &journal{}
	res, err := a.Run(context.Background(), Request{Messages: user("go"), Record: j, Tools: []fantasy.AgentTool{weather()}})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopClient || n.Load() != 1 || len(j.compacts) != 0 {
		t.Fatalf("result %+v n=%d compacts=%d", res, n.Load(), len(j.compacts))
	}
	if got := roles(j.msgs); got != "assistant,tool" || len(j.msgs[1].Content) != 1 {
		t.Fatalf("persisted %s %+v", got, j.msgs)
	}
	if s := m.calls[0].Tools[1].(fantasy.FunctionTool).InputSchema; s["required"] == nil {
		t.Fatalf("schema %+v", s)
	}

	history := append(user("go"), j.msgs...)
	pending, answered := ToolCalls(history)
	if !pending["c2"] || pending["c1"] || !answered["c1"] || len(pending) != 1 {
		t.Fatalf("pending %v answered %v", pending, answered)
	}
	history = append(history, ClientResult("c2", fantasy.ToolResultOutputContentText{Text: "sunny 20C"}))
	if p, _ := ToolCalls(history); len(p) != 0 {
		t.Fatalf("still pending %v", p)
	}
	j2 := &journal{}
	a.Compaction = nil
	res, err = a.Run(context.Background(), Request{Messages: history, Record: j2, Tools: []fantasy.AgentTool{weather()}})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("resume %+v %v", res, err)
	}
	// 两行结果并成一条，按调用顺序。
	prompt := m.calls[1].Prompt
	if got := roles(prompt); got != "user,assistant,tool" || len(prompt[2].Content) != 2 {
		t.Fatalf("prompt %s %+v", got, prompt)
	}
	if p, _ := fantasy.AsMessagePart[fantasy.ToolResultPart](prompt[2].Content[1]); p.ToolCallID != "c2" {
		t.Fatalf("order %+v", prompt[2].Content)
	}
}

func TestClientToolInvalidAndPendingAfterUser(t *testing.T) {
	m := &fakeModel{turns: []turn{
		toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "weather", `{}`}),
		text("ok"),
	}}
	a := &Agent{Model: m}
	j := &journal{}
	res, err := a.Run(context.Background(), Request{Messages: user("go"), Record: j, Tools: []fantasy.AgentTool{weather()}})
	// 缺必填参数的调用不交给调用方，错误直接给模型。
	if err != nil || res.StopReason != StopCompleted || roles(j.msgs) != "assistant,tool,assistant" {
		t.Fatalf("%+v %v %s", res, err, roles(j.msgs))
	}

	history := append(user("go"), assistantCall("x"), fantasy.NewUserMessage("never mind"))
	if p, _ := ToolCalls(history); len(p) != 0 {
		t.Fatalf("pending after user %v", p)
	}
	if p, _ := ToolCalls(history[:2]); !p["x"] {
		t.Fatalf("pending %v", p)
	}
}
