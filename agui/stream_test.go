package agui

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/internal/memstore"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/session"
)

// textModel 每次回一段固定文本，gate 非空时等它放行。
type textModel struct{ gate chan struct{} }

func (m textModel) Stream(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	if m.gate != nil {
		select {
		case <-m.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func(yield func(fantasy.StreamPart) bool) {
		for _, p := range []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeTextStart, ID: "t"},
			{Type: fantasy.StreamPartTypeTextDelta, ID: "t", Delta: "ok"},
			{Type: fantasy.StreamPartTypeTextEnd, ID: "t"},
			{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{InputTokens: 10, OutputTokens: 2}},
		} {
			if !yield(p) {
				return
			}
		}
	}, nil
}

func (textModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("not implemented")
}
func (textModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not implemented")
}
func (textModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not implemented")
}
func (textModel) Provider() string { return "fake" }
func (textModel) Model() string    { return "fake" }

func collect(t *testing.T, seq func(func(Event) bool)) []Event {
	t.Helper()
	var out []Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range seq {
			if e != nil {
				out = append(out, e)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not end")
	}
	return out
}

func TestFollowRun(t *testing.T) {
	st := memstore.New()
	r := session.New(&loop.Agent{Model: textModel{}}, st)
	defer r.Close(context.Background())
	c := Codec{Namespace: "acme"}

	f := c.Follow(r, "t1")
	defer f.Close()
	// 另一个会话的 Run 与同会话里别的 Run 都不该混进来。
	other := c.Follow(r, "t2")
	defer other.Close()
	if _, err := r.Send("t2", session.Entry{Message: fantasy.NewUserMessage("x"), RunID: "r9"}); err != nil {
		t.Fatal(err)
	}
	collect(t, other.Run(context.Background(), "r9"))

	in := RunAgentInput{Messages: []InputMessage{{ID: "u1", Role: "user"}}}
	f.Known(in.UserMessageIDs()...)
	if _, err := r.Send("t1", session.Entry{ID: "u1", Message: fantasy.NewUserMessage("hi"), RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	evs := collect(t, f.Run(context.Background(), "r1"))
	if got := names(evs); got != "RUN_STARTED,TEXT_MESSAGE_START,TEXT_MESSAGE_CONTENT,TEXT_MESSAGE_END,RUN_FINISHED" {
		t.Fatalf("events %s", got)
	}
	text := evs[1].(TextMessageStart).MessageID

	// 流式事件与历史的 id 一致。
	page, err := c.History(context.Background(), st, "t1", "", 10)
	if err != nil || page.More || len(page.Messages) != 2 || page.Messages[0].ID != "u1" || page.Messages[1].ID != text {
		t.Fatalf("history %+v %v", page, err)
	}
}

// run_end 因消费慢被丢：会话空闲且缓冲已空时补发结束。
func TestFollowRunLostEnd(t *testing.T) {
	r := session.New(&loop.Agent{Model: textModel{}}, memstore.New())
	defer r.Close(context.Background())
	ch := make(chan session.Event, 4)
	f := &Follower{Translator: Codec{}.NewTranslator("t1"), C: ch, KeepAlive: 10 * time.Millisecond, runner: r, unsub: func() {}}
	ch <- session.Event{Run: "r1", Event: loop.Event{Type: session.EventRunStart}}
	ch <- session.Event{Run: "r1", Event: loop.Event{Type: loop.EventTextStart, MessageID: "a1"}}
	evs := collect(t, f.Run(context.Background(), "r1"))
	if got := names(evs); got != "RUN_STARTED,TEXT_MESSAGE_START,TEXT_MESSAGE_END,RUN_FINISHED" {
		t.Fatalf("events %s", got)
	}
}

func TestFollowRunHeartbeat(t *testing.T) {
	gate := make(chan struct{})
	r := session.New(&loop.Agent{Model: textModel{gate: gate}}, memstore.New())
	defer r.Close(context.Background())
	f := Codec{}.Follow(r, "t1")
	defer f.Close()
	f.KeepAlive = 10 * time.Millisecond
	if _, err := r.Send("t1", session.Entry{Message: fantasy.NewUserMessage("hi"), RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	beats := 0
	for e := range f.Run(context.Background(), "r1") {
		if e == nil {
			if beats++; beats == 3 {
				close(gate)
			}
		}
	}
	if beats < 3 || f.InRun() {
		t.Fatalf("beats %d, in run %v", beats, f.InRun())
	}
}

func TestHistoryPages(t *testing.T) {
	st := memstore.New()
	ctx := context.Background()
	var msgs []loop.Msg
	for _, id := range []string{"u1", "u2", "u3"} {
		msgs = append(msgs, loop.Msg{ID: id, Message: fantasy.NewUserMessage(id)})
	}
	st.Append(ctx, "s", msgs)
	st.Compact(ctx, "s", fantasy.Message{}, 0)
	var ids []string
	before := ""
	for {
		p, err := (Codec{}).History(ctx, st, "s", before, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range p.Messages {
			ids = append(ids, m.ID)
		}
		if !p.More {
			break
		}
		before = p.Before
	}
	if strings.Join(ids, ",") != "u2,u3,u1" {
		t.Fatalf("pages %v", ids)
	}
}

func TestSSE(t *testing.T) {
	w := httptest.NewRecorder()
	s, err := NewSSE(w)
	if err != nil {
		t.Fatal(err)
	}
	s.Send(RunStarted{ThreadID: "t", RunID: "r"}, TextMessageEnd{MessageID: "m"})
	s.Ping()
	want := `data: {"type":"RUN_STARTED","threadId":"t","runId":"r","protocolVersion":"1.0"}` + "\n\n" +
		`data: {"type":"TEXT_MESSAGE_END","messageId":"m"}` + "\n\n: ping\n\n"
	if w.Body.String() != want || w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed {
		t.Fatalf("body %q", w.Body.String())
	}
}
