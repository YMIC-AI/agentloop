package loop

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
)

type turn func(call fantasy.Call) []fantasy.StreamPart

type fakeModel struct {
	mu    sync.Mutex
	turns []turn
	calls []fantasy.Call
}

func (m *fakeModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.mu.Lock()
	m.calls = append(m.calls, call)
	i := len(m.calls) - 1
	m.mu.Unlock()
	if i >= len(m.turns) {
		return nil, errors.New("fakeModel: no more turns")
	}
	parts := m.turns[i](call)
	return func(yield func(fantasy.StreamPart) bool) {
		for _, p := range parts {
			if !yield(p) {
				return
			}
		}
	}, nil
}

func (m *fakeModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("not implemented")
}
func (m *fakeModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *fakeModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *fakeModel) Provider() string { return "fake" }
func (m *fakeModel) Model() string    { return "fake" }

func usage(in int64) fantasy.Usage { return fantasy.Usage{InputTokens: in, OutputTokens: 10} }

func text(s string, u ...fantasy.Usage) turn {
	return func(fantasy.Call) []fantasy.StreamPart {
		fin := fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop}
		if len(u) > 0 {
			fin.Usage = u[0]
		}
		return []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeTextStart, ID: "t"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: s},
			{Type: fantasy.StreamPartTypeTextEnd, ID: "t"},
			fin,
		}
	}
}

type tc struct{ id, name, input string }

func toolCalls(finish fantasy.FinishReason, calls ...tc) turn {
	return func(fantasy.Call) []fantasy.StreamPart {
		var parts []fantasy.StreamPart
		for _, c := range calls {
			parts = append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: c.id, ToolCallName: c.name, ToolCallInput: c.input})
		}
		return append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: finish})
	}
}

type echoInput struct {
	Msg string `json:"msg" description:"message"`
}

func echoTool(n *atomic.Int32) fantasy.AgentTool {
	return fantasy.NewAgentTool("echo", "echo back", func(_ context.Context, in echoInput, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		n.Add(1)
		return fantasy.NewTextResponse("echo:" + in.Msg), nil
	})
}

type journal struct {
	mu       sync.Mutex
	msgs     []fantasy.Message
	ids      []string
	compacts []Compacted
	tokens   []int64
	fail     error
}

func (j *journal) Append(_ context.Context, msgs []Msg) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fail != nil {
		return j.fail
	}
	for _, m := range msgs {
		j.msgs = append(j.msgs, m.Message)
		j.ids = append(j.ids, m.ID)
	}
	return nil
}

func (j *journal) Compacted(_ context.Context, c Compacted) error {
	j.compacts = append(j.compacts, c)
	return nil
}

func (j *journal) ContextTokens(_ context.Context, n int64) error {
	j.tokens = append(j.tokens, n)
	return nil
}

func user(s string) []fantasy.Message { return []fantasy.Message{fantasy.NewUserMessage(s)} }

func roles(msgs []fantasy.Message) string {
	var b []string
	for _, m := range msgs {
		b = append(b, string(m.Role))
	}
	return strings.Join(b, ",")
}

func output(t *testing.T, m fantasy.Message, i int) fantasy.ToolResultOutputContent {
	t.Helper()
	p, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](m.Content[i])
	if !ok {
		t.Fatalf("part %d is not a tool result", i)
	}
	return p.Output
}

func errText(o fantasy.ToolResultOutputContent) string {
	if e, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](o); ok && e.Error != nil {
		return e.Error.Error()
	}
	return ""
}

func TestToolLoopPersistsInOrder(t *testing.T) {
	var n atomic.Int32
	m := &fakeModel{turns: []turn{
		toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "echo", `{"msg":"hi"}`}),
		text("done"),
	}}
	a := &Agent{Model: m, System: "sys", Tools: []fantasy.AgentTool{echoTool(&n)}}
	j := &journal{}
	var events []EventType
	ids := map[EventType]string{}
	res, err := a.Run(context.Background(), Request{Messages: user("go"), Record: j, Emit: func(e Event) {
		events = append(events, e.Type)
		ids[e.Type] = e.MessageID
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopCompleted || res.Steps != 2 || n.Load() != 1 {
		t.Fatalf("result %+v n=%d", res, n.Load())
	}
	if got := roles(j.msgs); got != "assistant,tool,assistant" {
		t.Fatalf("persisted %s", got)
	}
	if got := roles(m.calls[1].Prompt); got != "system,user,assistant,tool" {
		t.Fatalf("second prompt %s", got)
	}
	want := "step_start,tool_call_start,tool_call_args,tool_call_end,tool_result,step_start,text_start,text_delta,text_end"
	if got := joinTypes(events); got != want {
		t.Fatalf("events %s", got)
	}
	// 流式事件的 id 就是落库的 id。
	if ids[EventToolCallStart] != j.ids[0] || ids[EventToolResult] != ToolResultID(j.ids[1], "c1") || ids[EventTextDelta] != j.ids[2] || j.ids[0] == j.ids[2] {
		t.Fatalf("ids %v persisted %v", ids, j.ids)
	}
}

func joinTypes(ts []EventType) string {
	var b []string
	for _, t := range ts {
		b = append(b, string(t))
	}
	return strings.Join(b, ",")
}

func TestStopFinishWithToolCallsStillExecutes(t *testing.T) {
	var n atomic.Int32
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonStop, tc{"c1", "echo", `{"msg":"hi"}`}), text("done")}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}}
	res, err := a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil || n.Load() != 1 || res.Steps != 2 {
		t.Fatalf("err=%v n=%d steps=%d", err, n.Load(), res.Steps)
	}
}

func TestTruncatedCallAnsweredNotExecuted(t *testing.T) {
	var n atomic.Int32
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonLength, tc{"c1", "echo", `{"msg":"tru`})}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}}
	res, err := a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil || n.Load() != 0 {
		t.Fatalf("err=%v n=%d", err, n.Load())
	}
	if got := roles(res.Messages); got != "user,assistant,tool" {
		t.Fatalf("roles %s", got)
	}
	if !strings.Contains(errText(output(t, res.Messages[2], 0)), "length") {
		t.Fatalf("result %+v", output(t, res.Messages[2], 0))
	}
}

func TestToolErrorsBecomeResults(t *testing.T) {
	fail := fantasy.NewAgentTool("fail", "fails", func(context.Context, echoInput, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.ToolResponse{}, errors.New("disk on fire")
	})
	boom := fantasy.NewAgentTool("boom", "panics", func(context.Context, echoInput, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		panic("oops")
	})
	m := &fakeModel{turns: []turn{
		toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "fail", `{"msg":"a"}`}, tc{"c2", "boom", `{"msg":"a"}`}, tc{"c3", "nope", `{}`}, tc{"c4", "fail", `{}`}),
		text("recovered"),
	}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{fail, boom}}
	res, err := a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil {
		t.Fatal(err)
	}
	tm := res.Messages[2]
	for i, want := range []string{"disk on fire", "panicked", "tool not found", "missing required parameter"} {
		if got := errText(output(t, tm, i)); !strings.Contains(got, want) {
			t.Fatalf("result %d = %q, want %q", i, got, want)
		}
	}
}

func TestParallelToolsKeepCallOrder(t *testing.T) {
	gate := make(chan struct{})
	var started atomic.Int32
	slow := fantasy.NewParallelAgentTool("slow", "waits", func(_ context.Context, in echoInput, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		if started.Add(1) == 2 {
			close(gate)
		}
		<-gate
		return fantasy.NewTextResponse(in.Msg), nil
	})
	m := &fakeModel{turns: []turn{
		toolCalls(fantasy.FinishReasonToolCalls, tc{"a", "slow", `{"msg":"1"}`}, tc{"b", "slow", `{"msg":"2"}`}),
		text("ok"),
	}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{slow}}
	res, err := a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"1", "2"} {
		o, _ := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](output(t, res.Messages[2], i))
		if o.Text != want {
			t.Fatalf("result %d = %q", i, o.Text)
		}
	}
}

func TestInboxMergedBeforeEachStep(t *testing.T) {
	var n atomic.Int32
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "echo", `{"msg":"a"}`}), text("ok")}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}}
	calls := 0
	inbox := func() []Msg {
		calls++
		if calls == 2 {
			return []Msg{{ID: "u2", Message: fantasy.NewUserMessage("also b")}}
		}
		return nil
	}
	j := &journal{}
	res, err := a.Run(context.Background(), Request{Messages: user("go"), Inbox: inbox, Record: j})
	if err != nil {
		t.Fatal(err)
	}
	if got := roles(res.Messages); got != "user,assistant,tool,user,assistant" {
		t.Fatalf("roles %s", got)
	}
	if got := roles(j.msgs); got != "assistant,tool,user,assistant" || j.ids[2] != "u2" {
		t.Fatalf("persisted %s %v", got, j.ids)
	}
}

func TestStreamedToolCallStale(t *testing.T) {
	var n atomic.Int32
	stream := func(fin fantasy.FinishReason, call bool) turn {
		return func(fantasy.Call) []fantasy.StreamPart {
			parts := []fantasy.StreamPart{
				{Type: fantasy.StreamPartTypeToolInputStart, ID: "c1", ToolCallName: "echo"},
				{Type: fantasy.StreamPartTypeToolInputDelta, ID: "c1", Delta: `{"msg":"hi"`},
				{Type: fantasy.StreamPartTypeToolInputEnd, ID: "c1"},
			}
			if call {
				parts = append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "c1", ToolCallName: "echo", ToolCallInput: `{"msg":"hi"`})
			}
			return append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fin})
		}
	}
	for name, turns := range map[string][]turn{
		"repaired":  {stream(fantasy.FinishReasonToolCalls, true), text("done")},
		"truncated": {stream(fantasy.FinishReasonLength, false)},
	} {
		a := &Agent{Model: &fakeModel{turns: turns}, Tools: []fantasy.AgentTool{echoTool(&n)}}
		var events []EventType
		if _, err := a.Run(context.Background(), Request{Messages: user("go"), Emit: func(e Event) { events = append(events, e.Type) }}); err != nil {
			t.Fatal(name, err)
		}
		if got := joinTypes(events); !strings.Contains(got, "tool_call_end,stale") {
			t.Fatalf("%s: %s", name, got)
		}
	}
}

func TestRepeatedToolCallsAndRecordError(t *testing.T) {
	var n atomic.Int32
	again := toolCalls(fantasy.FinishReasonToolCalls, tc{"c", "echo", `{"msg":"x"}`})
	other := toolCalls(fantasy.FinishReasonToolCalls, tc{"c", "echo", `{"msg":"y"}`})
	turns := make([]turn, 20)
	for i := range turns {
		turns[i] = again
	}
	a := &Agent{Model: &fakeModel{turns: turns}, Tools: []fantasy.AgentTool{echoTool(&n)}}
	res, err := a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil || res.StopReason != StopRepeated || res.Steps != 10 {
		t.Fatalf("err=%v %+v", err, res)
	}
	// 交替两种调用，10 步里各 5 次，不超过上限。
	turns = nil
	for range 6 {
		turns = append(turns, again, other)
	}
	a.Model = &fakeModel{turns: append(turns, text("done"))}
	res, err = a.Run(context.Background(), Request{Messages: user("go")})
	if err != nil || res.StopReason != StopCompleted || res.Steps != 13 {
		t.Fatalf("err=%v %+v", err, res)
	}

	boom := errors.New("db down")
	a = &Agent{Model: &fakeModel{turns: []turn{text("x")}}}
	if _, err := a.Run(context.Background(), Request{Messages: user("go"), Record: &journal{fail: boom}}); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}

func TestModelErrorRetriedOnce(t *testing.T) {
	fail := func(fantasy.Call) []fantasy.StreamPart {
		return []fantasy.StreamPart{{Type: fantasy.StreamPartTypeError, Error: &fantasy.ProviderError{Message: "overloaded", StatusCode: 503}}}
	}
	run := func(turns ...turn) (int, int, error) {
		m := &fakeModel{turns: turns}
		a := &Agent{Model: m, RetryDelay: time.Millisecond}
		retries := 0
		_, err := a.Run(context.Background(), Request{Messages: user("hi"), Emit: func(e Event) {
			if e.Type == EventRetry {
				retries++
			}
		}})
		return len(m.calls), retries, err
	}
	if calls, retries, err := run(fail, text("ok")); err != nil || calls != 2 || retries != 1 {
		t.Fatalf("recover: calls=%d retries=%d err=%v", calls, retries, err)
	}
	calls, _, err := run(fail, fail, text("never"))
	var pe *fantasy.ProviderError
	if calls != 2 || !errors.As(err, &pe) || pe.StatusCode != 503 {
		t.Fatalf("give up: calls=%d err=%v", calls, err)
	}
	// 网络错误不是 ProviderError，fantasy 回调给的是 nil，重试事件照样带原始错误。
	netFail := func(fantasy.Call) []fantasy.StreamPart {
		return []fantasy.StreamPart{{Type: fantasy.StreamPartTypeError, Error: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}}}
	}
	m := &fakeModel{turns: []turn{netFail, text("ok")}}
	var got string
	if _, err := (&Agent{Model: m, RetryDelay: time.Millisecond}).Run(context.Background(), Request{Messages: user("hi"), Emit: func(e Event) {
		if e.Type == EventRetry {
			got = e.Text
		}
	}}); err != nil || len(m.calls) != 2 || !strings.Contains(got, "connection reset") {
		t.Fatalf("net error: calls=%d retry=%q err=%v", len(m.calls), got, err)
	}
}

func TestDuplicateToolAndNothingToAnswer(t *testing.T) {
	var n atomic.Int32
	m := &fakeModel{turns: []turn{text("never")}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n), echoTool(&n)}}
	if _, err := a.Run(context.Background(), Request{Messages: user("go")}); !errors.Is(err, ErrDuplicateTool) {
		t.Fatalf("err=%v", err)
	}
	a.Tools = nil
	if _, err := a.Run(context.Background(), Request{}); !errors.Is(err, ErrNothingToAnswer) {
		t.Fatalf("err=%v", err)
	}
	if len(m.calls) != 0 {
		t.Fatal("model must not be called")
	}
}

func TestCancelMidStreamPersistsPartial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	m := &fakeModel{turns: []turn{func(fantasy.Call) []fantasy.StreamPart {
		cancel()
		return []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeToolCall, ID: "c1", ToolCallName: "echo", ToolCallInput: `{"msg":"a"}`},
			{Type: fantasy.StreamPartTypeTextStart, ID: "t"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "half"},
			{Type: fantasy.StreamPartTypeError, Error: context.Canceled},
		}
	}}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}}
	j := &journal{}
	_, err := a.Run(ctx, Request{Messages: user("go"), Record: j})
	if !errors.Is(err, context.Canceled) || n.Load() != 0 {
		t.Fatalf("err=%v n=%d", err, n.Load())
	}
	if got := roles(j.msgs); got != "assistant,tool" {
		t.Fatalf("persisted %s", got)
	}
	if txt, ok := fantasy.AsMessagePart[fantasy.TextPart](j.msgs[0].Content[1]); !ok || txt.Text != "half" {
		t.Fatalf("assistant %+v", j.msgs[0].Content)
	}
	if got := errText(output(t, j.msgs[1], 0)); got != errCanceled.Error() {
		t.Fatalf("result %q", got)
	}
}

func TestCancelSkipsPendingTools(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stop := fantasy.NewAgentTool("stop", "cancels", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		cancel()
		return fantasy.NewTextResponse("stopped"), nil
	})
	var n atomic.Int32
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "stop", `{}`}, tc{"c2", "echo", `{"msg":"x"}`})}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{stop, echoTool(&n)}}
	res, err := a.Run(ctx, Request{Messages: user("go")})
	if !errors.Is(err, context.Canceled) || n.Load() != 0 {
		t.Fatalf("err=%v n=%d", err, n.Load())
	}
	if got := errText(output(t, res.Messages[2], 1)); got != errCanceled.Error() {
		t.Fatalf("second %q", got)
	}
	if o, ok := output(t, res.Messages[2], 0).(fantasy.ToolResultOutputContentText); !ok || o.Text != "stopped" {
		t.Fatalf("first %+v", output(t, res.Messages[2], 0))
	}
}

func TestCancelWhileRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	slow := fantasy.NewAgentTool("slow", "canceled midway", func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		cancel()
		return fantasy.ToolResponse{}, ctx.Err()
	})
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "slow", `{}`})}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{slow}}
	res, err := a.Run(ctx, Request{Messages: user("go")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if got := errText(output(t, res.Messages[2], 0)); got != errCanceledRun.Error() {
		t.Fatalf("result %q", got)
	}
}

func TestProgressReported(t *testing.T) {
	tool := fantasy.NewAgentTool("work", "reports", func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		ReportProgress(ctx, Progress{Message: "half", Progress: 1, Total: 2})
		return fantasy.NewTextResponse("ok"), nil
	})
	m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "work", `{}`}), text("done")}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{tool}}
	var got []Event
	if _, err := a.Run(context.Background(), Request{Messages: user("go"), Emit: func(e Event) {
		if e.Type == EventToolProgress {
			got = append(got, e)
		}
	}}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ToolCallID != "c1" || got[0].Text != "half" || got[0].Total != 2 {
		t.Fatalf("progress %+v", got)
	}
}

func assistantCall(ids ...string) fantasy.Message {
	m := fantasy.Message{Role: fantasy.MessageRoleAssistant}
	for _, id := range ids {
		m.Content = append(m.Content, fantasy.ToolCallPart{ToolCallID: id, ToolName: "echo", Input: "{}"})
	}
	return m
}

func toolResult(id, s string) fantasy.Message {
	return fantasy.Message{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
		fantasy.ToolResultPart{ToolCallID: id, Output: fantasy.ToolResultOutputContentText{Text: s}},
	}}
}

func TestRepair(t *testing.T) {
	msgs := []fantasy.Message{
		fantasy.NewUserMessage("a"),
		assistantCall("x", "y"),
		toolResult("y", "Y"),
		toolResult("stray", "?"),
		fantasy.NewUserMessage("b"),
		assistantCall("z"),
	}
	got := Repair(msgs)
	if r := roles(got); r != "user,assistant,tool,user,assistant,tool" {
		t.Fatalf("roles %s", r)
	}
	if len(got[2].Content) != 2 || errText(output(t, got[2], 0)) != errInterrupted.Error() {
		t.Fatalf("first batch %+v", got[2].Content)
	}
	if o, _ := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](output(t, got[2], 1)); o.Text != "Y" {
		t.Fatalf("y = %+v", output(t, got[2], 1))
	}
	if errText(output(t, got[5], 0)) != errInterrupted.Error() {
		t.Fatalf("z = %+v", got[5].Content)
	}
}

func TestRequestToolsOnlyForThisRun(t *testing.T) {
	var n atomic.Int32
	extra := fantasy.NewAgentTool("extra", "x", func(context.Context, echoInput, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("ok"), nil
	})
	m := &fakeModel{turns: []turn{text("a"), text("b")}}
	a := &Agent{Model: m, Tools: make([]fantasy.AgentTool, 1, 4)}
	a.Tools[0] = echoTool(&n)
	if _, err := a.Run(context.Background(), Request{Messages: user("go"), Tools: []fantasy.AgentTool{extra}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), Request{Messages: user("go")}); err != nil {
		t.Fatal(err)
	}
	if len(m.calls[0].Tools) != 2 || len(m.calls[1].Tools) != 1 || len(a.Tools) != 1 {
		t.Fatalf("tools %d %d %d", len(m.calls[0].Tools), len(m.calls[1].Tools), len(a.Tools))
	}
}

func TestStampTime(t *testing.T) {
	now = func() time.Time { return time.Date(2026, 11, 9, 7, 4, 5, 123e6, time.UTC) }
	defer func() { now = time.Now }()
	Location = time.FixedZone("CST", 8*3600)
	defer func() { Location = time.Local }()
	var n atomic.Int32
	m := &fakeModel{turns: []turn{
		toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "echo", `{"msg":"hi"}`}, tc{"c2", "nope", `{}`}),
		text("done"),
	}}
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}, StampTime: true}
	var got []string
	res, err := a.Run(context.Background(), Request{Messages: user("go"), Emit: func(e Event) {
		if e.Type == EventToolResult {
			got = append(got, e.Output)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	tag := "<current_time>2026-11-09T15:04:05.123+08:00 Monday</current_time>"
	ok, _ := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](output(t, res.Messages[2], 0))
	if ok.Text != "echo:hi\n\n"+tag || !strings.HasSuffix(errText(output(t, res.Messages[2], 1)), "\n\n"+tag) {
		t.Fatalf("stamped %+v", res.Messages[2])
	}
	if len(got) != 2 || got[0] != ok.Text || !IsTimeTag(tag) || IsTimeTag("x "+tag) {
		t.Fatalf("events %q", got)
	}
}
