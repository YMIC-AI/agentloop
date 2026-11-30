package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/internal/memstore"
	"github.com/ymic-ai/agentloop/loop"
)

type memStore struct {
	*memstore.Store
	mu      sync.Mutex
	compact int
	ids     []string
	// 非 nil 时 Load / Append 报这个错。
	loadErr, appendErr error
}

func newMem() *memStore { return &memStore{Store: memstore.New()} }

func (s *memStore) Load(ctx context.Context, id string) ([]fantasy.Message, int64, error) {
	s.mu.Lock()
	err := s.loadErr
	s.mu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	return s.Store.Load(ctx, id)
}

func (s *memStore) Append(ctx context.Context, id string, msgs []loop.Msg) error {
	s.mu.Lock()
	err := s.appendErr
	if err == nil {
		for _, m := range msgs {
			s.ids = append(s.ids, m.ID)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.Append(ctx, id, msgs)
}

func (s *memStore) Compact(ctx context.Context, id string, summary fantasy.Message, tokens int64) error {
	s.mu.Lock()
	s.compact++
	s.mu.Unlock()
	return s.Store.Compact(ctx, id, summary, tokens)
}

func (s *memStore) msgs(id string) []fantasy.Message {
	m, _, _ := s.Store.Load(context.Background(), id)
	return m
}

func (s *memStore) roles(id string) string {
	var b []string
	for _, m := range s.msgs(id) {
		r := string(m.Role)
		if m.Role == fantasy.MessageRoleUser {
			r = "u:" + loop.TextOf(m)
		}
		b = append(b, r)
	}
	return strings.Join(b, ",")
}

// model 每次调用先把 prompt 交给 seen，再等 step 放行；回复固定为一段文本，或 fail 指定的错误。
type model struct {
	seen chan fantasy.Prompt
	step chan error
}

func newModel() *model { return &model{seen: make(chan fantasy.Prompt, 16), step: make(chan error)} }

func (m *model) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.seen <- call.Prompt
	select {
	case err := <-m.step:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return func(yield func(fantasy.StreamPart) bool) {
		for _, p := range []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeTextStart, ID: "t"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "ok"},
			{Type: fantasy.StreamPartTypeTextEnd, ID: "t"},
			{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{InputTokens: 100, OutputTokens: 5}},
		} {
			if !yield(p) {
				return
			}
		}
	}, nil
}

func (m *model) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("not implemented")
}
func (m *model) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *model) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}
func (m *model) Provider() string { return "fake" }
func (m *model) Model() string    { return "fake" }

func (m *model) waitCall(t *testing.T) fantasy.Prompt {
	t.Helper()
	select {
	case p := <-m.seen:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("model not called")
		return nil
	}
}

func userEntry(s string, meta map[string]any) Entry {
	return Entry{Message: fantasy.NewUserMessage(s), Meta: meta}
}

func setup() (*Runner, *memStore, *model, chan RunEnd) {
	m := newModel()
	s := newMem()
	r := New(&loop.Agent{Model: m, MaxRetries: -1}, s)
	ends := make(chan RunEnd, 16)
	r.OnRunEnd(func(_ string, e RunEnd) { ends <- e })
	return r, s, m, ends
}

func waitEnd(t *testing.T, ends chan RunEnd) RunEnd {
	t.Helper()
	select {
	case e := <-ends:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("run did not end")
		return RunEnd{}
	}
}

func send(t *testing.T, r *Runner, id string, e Entry) {
	t.Helper()
	if _, err := r.Send(id, e); err != nil {
		t.Fatal(err)
	}
}

func TestRunPersistsAndPublishes(t *testing.T) {
	r, s, m, ends := setup()
	events, unsub := r.Subscribe("s1")
	defer unsub()
	send(t, r, "s1", userEntry("hi", nil))
	m.waitCall(t)
	m.step <- nil
	e := waitEnd(t, ends)
	if e.Err != nil || len(e.Texts) != 1 || e.Texts[0] != "ok" || e.LastID == "" {
		t.Fatalf("end %+v", e)
	}
	if got := s.roles("s1"); got != "u:hi,assistant" {
		t.Fatalf("stored %s", got)
	}
	var types []string
	for len(events) > 0 {
		ev := <-events
		if ev.Run != e.RunID {
			t.Fatalf("event run %q", ev.Run)
		}
		types = append(types, string(ev.Type))
	}
	if got := strings.Join(types, ","); got != "run_start,user_message,step_start,text_start,text_delta,text_end,run_end" {
		t.Fatalf("events %s", got)
	}
	if _, n, _ := s.Load(context.Background(), "s1"); n != 105 {
		t.Fatalf("tokens %d", n)
	}
}

func TestQueuedSameMetaMergedOtherMetaNextRun(t *testing.T) {
	r, s, m, ends := setup()
	a, b := map[string]any{"user-id": "a"}, map[string]any{"user-id": "b"}
	send(t, r, "s1", userEntry("1", a))
	m.waitCall(t)
	send(t, r, "s1", userEntry("2", a))
	send(t, r, "s1", userEntry("3", b))
	send(t, r, "s1", userEntry("4", a))
	m.step <- nil
	waitEnd(t, ends)
	// 第一轮在首步前已取走 1；"2" 要等下一步，但模型直接回答结束了，所以 2 与 3、4 都还在队里，按 meta 连续段分轮。
	p := m.waitCall(t)
	if got := len(p); got != 3 {
		t.Fatalf("second run prompt %d", got)
	}
	m.step <- nil
	waitEnd(t, ends)
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	if got := s.roles("s1"); got != "u:1,assistant,u:2,assistant,u:3,assistant,u:4,assistant" {
		t.Fatalf("stored %s", got)
	}
}

func TestInboxMergesMidRun(t *testing.T) {
	m := newModel()
	s := newMem()
	gate := make(chan struct{})
	tool := fantasy.NewAgentTool("wait", "waits", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		<-gate
		return fantasy.NewTextResponse("done"), nil
	})
	calls := 0
	tm := &toolModel{model: m, first: func() bool { calls++; return calls == 1 }}
	r := New(&loop.Agent{Model: tm, Tools: []fantasy.AgentTool{tool}, MaxRetries: -1}, s)
	ends := make(chan RunEnd, 4)
	r.OnRunEnd(func(_ string, e RunEnd) { ends <- e })

	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	m.step <- nil
	send(t, r, "s1", userEntry("2", nil))
	close(gate)
	p := m.waitCall(t)
	if len(p) != 4 {
		t.Fatalf("second step prompt %d", len(p))
	}
	m.step <- nil
	waitEnd(t, ends)
	if got := s.roles("s1"); got != "u:1,assistant,tool,u:2,assistant" {
		t.Fatalf("stored %s", got)
	}
}

// toolModel 第一次调用回一个 wait 工具调用，之后交给 model。
type toolModel struct {
	*model
	first func() bool
}

func (m *toolModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if !m.first() {
		return m.model.Stream(ctx, call)
	}
	m.seen <- call.Prompt
	<-m.step
	return func(yield func(fantasy.StreamPart) bool) {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: "c1", ToolCallName: "wait", ToolCallInput: `{}`})
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls})
	}, nil
}

func TestCancelSoftKeepsExternal(t *testing.T) {
	r, s, m, ends := setup()
	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", userEntry("2", map[string]any{"x": 1}))
	send(t, r, "s1", Entry{Source: SourceExternal, Message: fantasy.NewUserMessage("ext"), Meta: map[string]any{"x": 1}})
	r.Cancel("s1", false)
	if e := waitEnd(t, ends); !e.Canceled {
		t.Fatalf("end %+v", e)
	}
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	if got := s.roles("s1"); got != "u:1,u:ext,assistant" {
		t.Fatalf("stored %s", got)
	}

	send(t, r, "s1", userEntry("3", nil))
	m.waitCall(t)
	send(t, r, "s1", Entry{Source: SourceExternal, Message: fantasy.NewUserMessage("ext2"), Meta: map[string]any{"x": 1}})
	r.Cancel("s1", true)
	waitEnd(t, ends)
	time.Sleep(50 * time.Millisecond)
	if r.Busy("s1") {
		t.Fatal("hard cancel must drop external entries too")
	}
}

func TestDedup(t *testing.T) {
	r, s, m, ends := setup()
	e := userEntry("1", nil)
	e.ID = "evt"
	send(t, r, "s1", e)
	if n, _ := r.Send("s1", e); n != 0 {
		t.Fatal("expected duplicate")
	}
	if seen := r.Seen("s1", []string{"evt", "other"}); !seen["evt"] || seen["other"] {
		t.Fatalf("seen = %v", seen)
	}
	if n, _ := r.Send("s2", e); n != 1 {
		t.Fatal("dedup is per session")
	}
	for range 2 {
		m.waitCall(t)
		m.step <- nil
		waitEnd(t, ends)
	}
	s.Store.Append(context.Background(), "s1", []loop.Msg{{ID: "stored", Message: fantasy.NewUserMessage("x")}})
	got, err := r.Delivered(context.Background(), "s1", []string{"evt", "stored", "other"})
	if err != nil || !got["evt"] || !got["stored"] || got["other"] {
		t.Fatalf("delivered = %v, %v", got, err)
	}
}

func TestStartBatchAndBusy(t *testing.T) {
	r, s, m, ends := setup()
	a, b := userEntry("a", nil), userEntry("b", nil)
	a.ID, a.RunID, b.ID = "ma", "run-1", "mb"
	if n, err := r.Start("s1", a, b); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	m.waitCall(t)
	if _, err := r.Start("s1", userEntry("c", nil)); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
	m.step <- nil
	if e := waitEnd(t, ends); e.RunID != "run-1" {
		t.Fatalf("run id %q", e.RunID)
	}
	if got := s.roles("s1"); got != "u:a,u:b,assistant" || s.ids[0] != "ma" || s.ids[1] != "mb" || s.ids[2] == "" {
		t.Fatalf("stored %s %v", got, s.ids)
	}
	if n, err := r.Start("s1", a, b); n != 0 || err != nil || r.Busy("s1") {
		t.Fatal("all duplicates: nothing to run")
	}
}

func TestMaxRuns(t *testing.T) {
	r, _, m, ends := setup()
	r.MaxRuns = func() int { return 1 }
	limited := func(text, id string) Entry {
		e := userEntry(text, nil)
		e.ID, e.Limited = id, true
		return e
	}
	send(t, r, "im", userEntry("a", nil))
	m.waitCall(t)
	if _, err := r.Send("web", limited("b", "mb")); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("over limit: %v", err)
	}
	if _, err := r.Send("web", Entry{Command: CmdCompact, Limited: true}); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("compact over limit: %v", err)
	}
	if n, err := r.Send("im", limited("c", "mc")); n != 1 || err != nil {
		t.Fatalf("running session takes no new slot: %d %v", n, err)
	}
	send(t, r, "sched", userEntry("d", nil))
	m.waitCall(t)
	m.step <- nil
	m.step <- nil
	m.waitCall(t)
	m.step <- nil
	for range 3 {
		waitEnd(t, ends)
	}
	for r.Busy("im") || r.Busy("sched") {
		time.Sleep(time.Millisecond)
	}
	if n, err := r.Send("web", limited("b", "mb")); n != 1 || err != nil {
		t.Fatalf("rejected id must not be deduped: %d %v", n, err)
	}
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
}

func TestRunFailureContinuesQueue(t *testing.T) {
	r, s, m, ends := setup()
	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", cmd(CmdNew))
	send(t, r, "s1", userEntry("2", nil))
	m.step <- errors.New("bad request")
	if e := waitEnd(t, ends); e.Err == nil || e.Canceled {
		t.Fatalf("end %+v", e)
	}
	// 失败不清队列：/new 照常执行，2 落在切点之后。
	if e := waitEnd(t, ends); len(e.Texts) != 1 || !strings.HasPrefix(e.Texts[0], "已开始新会话") {
		t.Fatalf("new reply %+v", e)
	}
	if p := m.waitCall(t); len(p) != 1 || loop.TextOf(p[0]) != "2" {
		t.Fatalf("prompt after /new %+v", p)
	}
	m.step <- nil
	waitEnd(t, ends)
	if got := s.roles("s1"); got != "u:2,assistant" {
		t.Fatalf("stored %s", got)
	}
}

func TestLoadFailureKeepsBatch(t *testing.T) {
	r, s, _, ends := setup()
	s.loadErr = errors.New("db down")
	send(t, r, "s1", userEntry("1", nil))
	if e := waitEnd(t, ends); e.Err == nil {
		t.Fatalf("end %+v", e)
	}
	if got := s.roles("s1"); got != "u:1" {
		t.Fatalf("stored %s", got)
	}
}

func TestAppendFailureAllowsResend(t *testing.T) {
	r, s, m, ends := setup()
	s.appendErr = errors.New("db down")
	e := userEntry("1", nil)
	e.ID = "m1"
	send(t, r, "s1", e)
	waitEnd(t, ends)
	s.mu.Lock()
	s.appendErr = nil
	s.mu.Unlock()
	if n, err := r.Send("s1", e); n != 1 || err != nil {
		t.Fatalf("resend n=%d err=%v", n, err)
	}
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	if got := s.roles("s1"); got != "u:1,assistant" {
		t.Fatalf("stored %s", got)
	}
}

func TestCompactIsBarrier(t *testing.T) {
	m := newModel()
	s := newMem()
	summarized := make(chan []fantasy.Message, 1)
	r := New(&loop.Agent{Model: m, MaxRetries: -1, Compaction: &loop.Compaction{
		ContextWindow: 100_000,
		Summarize: func(_ context.Context, msgs []fantasy.Message) (string, fantasy.Usage, error) {
			summarized <- msgs
			return "S", fantasy.Usage{OutputTokens: 7}, nil
		},
	}}, s)
	ends := make(chan RunEnd, 4)
	r.OnRunEnd(func(_ string, e RunEnd) { ends <- e })
	compactErr := make(chan error, 1)
	r.OnCompactEnd = func(_ string, err error) { compactErr <- err }

	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", Entry{Command: CmdCompact})
	send(t, r, "s1", userEntry("2", nil))
	m.step <- nil
	waitEnd(t, ends)
	if got := <-summarized; len(got) != 2 {
		t.Fatalf("summarized %d", len(got))
	}
	if err := <-compactErr; err != nil {
		t.Fatal(err)
	}
	p := m.waitCall(t)
	if len(p) != 2 || !strings.HasPrefix(loop.TextOf(p[0]), strings.TrimSpace(loop.SummaryPrefix)) {
		t.Fatalf("prompt after compact %+v", p)
	}
	m.step <- nil
	waitEnd(t, ends)
}

func TestCloseFlushesQueue(t *testing.T) {
	r, s, m, ends := setup()
	compactErr := make(chan error, 1)
	r.OnCompactEnd = func(_ string, err error) { compactErr <- err }
	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", userEntry("2", map[string]any{"x": 1}))
	send(t, r, "s1", cmd(CmdNew))
	send(t, r, "s1", userEntry("3", nil))
	send(t, r, "s1", cmd(CmdCompact))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r.Close(ctx)
	if e := waitEnd(t, ends); !e.Canceled {
		t.Fatalf("end %+v", e)
	}
	if e := waitEnd(t, ends); len(e.Texts) != 1 || !strings.HasPrefix(e.Texts[0], "已开始新会话") {
		t.Fatalf("new reply %+v", e)
	}
	if e := waitEnd(t, ends); !errors.Is(e.Err, ErrDropped) {
		t.Fatalf("compact reply %+v", e)
	}
	if err := <-compactErr; !errors.Is(err, ErrDropped) {
		t.Fatalf("compact err %v", err)
	}
	if _, err := r.Send("s1", userEntry("4", nil)); !errors.Is(err, ErrClosed) {
		t.Fatalf("err %v", err)
	}
	// 2 落在 /new 之前（memStore 的切点清掉旧消息），3 在之后。
	if got := s.roles("s1"); got != "u:3" || s.compact != 1 {
		t.Fatalf("stored %s compact=%d", got, s.compact)
	}
}

func TestStampUserMessage(t *testing.T) {
	r, s, m, ends := setup()
	r.SetAgent(&loop.Agent{Model: m, MaxRetries: -1, StampTime: true})
	e := userEntry("hi", nil)
	send(t, r, "s1", e)
	m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	got := s.msgs("s1")[0].Content
	last, _ := fantasy.AsMessagePart[fantasy.TextPart](got[len(got)-1])
	if len(got) != 2 || !loop.IsTimeTag(last.Text) || len(e.Message.Content) != 1 {
		t.Fatalf("stored %+v", got)
	}
}

func cmd(c Command) Entry { return Entry{Command: c, Reply: true} }

func TestCommands(t *testing.T) {
	r, s, m, ends := setup()
	send(t, r, "s1", cmd(CmdInterrupt))
	if e := waitEnd(t, ends); len(e.Texts) != 1 || e.Texts[0] != "当前没有正在运行的任务。" {
		t.Fatalf("idle interrupt %+v", e)
	}

	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", userEntry("2", nil))
	send(t, r, "s1", cmd(CmdInterrupt))
	if e := waitEnd(t, ends); !e.Canceled {
		t.Fatalf("interrupted run %+v", e)
	}
	if e := waitEnd(t, ends); len(e.Texts) != 1 || e.Texts[0] != "已打断。" {
		t.Fatalf("interrupt reply %+v", e)
	}
	if got := s.roles("s1"); got != "u:1" {
		t.Fatalf("stored %s", got)
	}

	send(t, r, "s1", cmd(CmdCompact))
	if e := waitEnd(t, ends); len(e.Texts) != 1 || e.Texts[0] != "该助手没有配置上下文压缩。" {
		t.Fatalf("compact reply %+v", e)
	}

	send(t, r, "s1", cmd(CmdNew))
	if e := waitEnd(t, ends); len(e.Texts) != 1 || !strings.HasPrefix(e.Texts[0], "已开始新会话") {
		t.Fatalf("new reply %+v", e)
	}
	send(t, r, "s1", userEntry("3", nil))
	if p := m.waitCall(t); len(p) != 1 || loop.TextOf(p[0]) != "3" {
		t.Fatalf("prompt after /new %+v", p)
	}
	m.step <- nil
	waitEnd(t, ends)
}

func TestParseCommand(t *testing.T) {
	for in, want := range map[string]Command{
		"/new": CmdNew, "  /Interrupt\n": CmdInterrupt, "/COMPACT": CmdCompact,
		"/new please": "", "new": "", "/stop": "", "": "",
	} {
		if got := ParseCommand(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestSubscribeMarksGap(t *testing.T) {
	r := New(&loop.Agent{Model: newModel()}, newMem())
	ch, unsub := r.Subscribe("s")
	defer unsub()
	for range subBuffer + 1 {
		r.publish("s", Event{Run: "r"})
	}
	for range subBuffer {
		if (<-ch).Gap {
			t.Fatal("gap before the drop")
		}
	}
	r.publish("s", Event{Run: "r"})
	r.publish("s", Event{Run: "r"})
	if !(<-ch).Gap || (<-ch).Gap {
		t.Fatal("only the first event after a drop carries Gap")
	}
}

func TestNotifyIsBarrierAndSurvivesCancel(t *testing.T) {
	r, s, m, ends := setup()
	done := make(chan error, 2)
	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	send(t, r, "s1", Entry{ID: "inbox-1", Notify: "结果", Done: func(err error) { done <- err }})
	send(t, r, "s1", userEntry("2", nil))
	r.Cancel("s1", true)
	if e := waitEnd(t, ends); !e.Canceled {
		t.Fatalf("end %+v", e)
	}
	e := waitEnd(t, ends)
	if err := <-done; err != nil || len(e.Texts) != 1 || e.Texts[0] != "结果" || e.LastID != "inbox-1" {
		t.Fatalf("notify end %+v err %v", e, err)
	}
	if got := s.roles("s1"); got != "u:1,assistant" {
		t.Fatalf("stored %s", got)
	}
	if n, _ := r.Send("s1", Entry{ID: "inbox-1", Notify: "结果"}); n != 0 {
		t.Fatal("notify must be deduplicated")
	}

	// 由通知开头的会话，调模型时补一条占位的 user 消息。
	send(t, r, "s2", Entry{ID: "inbox-2", Notify: "早报"})
	waitEnd(t, ends)
	send(t, r, "s2", userEntry("展开说说", nil))
	p := m.waitCall(t)
	m.step <- nil
	waitEnd(t, ends)
	if len(p) != 3 || p[0].Role != fantasy.MessageRoleUser || p[1].Role != fantasy.MessageRoleAssistant || loop.TextOf(p[1]) != "早报" {
		t.Fatalf("prompt %+v", p)
	}
}

func TestCloseFlushesNotify(t *testing.T) {
	r, s, m, ends := setup()
	send(t, r, "s1", userEntry("1", nil))
	m.waitCall(t)
	done := make(chan error, 1)
	send(t, r, "s1", Entry{ID: "inbox-1", Notify: "结果", Done: func(err error) { done <- err }})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r.Close(ctx)
	waitEnd(t, ends)
	if e := waitEnd(t, ends); len(e.Texts) != 1 || e.Texts[0] != "结果" {
		t.Fatalf("notify end %+v", e)
	}
	if err := <-done; err != nil || s.roles("s1") != "u:1,assistant" {
		t.Fatalf("err %v stored %s", err, s.roles("s1"))
	}
}

func TestEntryKinds(t *testing.T) {
	r := New(&loop.Agent{}, newMem())
	user := fantasy.NewUserMessage("hi")
	for name, e := range map[string]Entry{
		"empty":            {},
		"message+command":  {Message: user, Command: CmdNew},
		"command+notify":   {Command: CmdNew, Notify: "x"},
		"reply on message": {Message: user, Reply: true},
		"done on command":  {Command: CmdNew, Done: func(error) {}},
		"assistant":        {Message: fantasy.Message{Role: fantasy.MessageRoleAssistant}},
	} {
		if _, err := r.Send("s1", e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
