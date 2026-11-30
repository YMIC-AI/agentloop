package loop

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
)

func summarizeTo(s string, seen *[]fantasy.Message) SummarizeFunc {
	return func(_ context.Context, msgs []fantasy.Message) (string, fantasy.Usage, error) {
		if seen != nil {
			*seen = msgs
		}
		return s, fantasy.Usage{OutputTokens: 50}, nil
	}
}

func partsText(m fantasy.Message) string {
	var b strings.Builder
	for _, p := range m.Content {
		if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func TestCompactFoldsTrailingUsers(t *testing.T) {
	var seen []fantasy.Message
	c := &Compaction{ContextWindow: 1000, Summarize: summarizeTo("S", &seen)}
	msgs := []fantasy.Message{fantasy.NewUserMessage("q1"), assistantCall("x"), toolResult("x", "r"), fantasy.NewUserMessage("q2"), fantasy.NewUserMessage("q3")}
	done, err := c.Compact(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 5 || done.Tokens != 50 {
		t.Fatalf("seen=%d tokens=%d", len(seen), done.Tokens)
	}
	got := partsText(done.Summary)
	if !strings.HasPrefix(got, SummaryPrefix+"S") || !strings.HasSuffix(got, LatestUserPrefix+"q2q3") {
		t.Fatalf("summary %q", got)
	}

	c.ContextWindow = 10
	done, _ = c.Compact(context.Background(), []fantasy.Message{fantasy.NewUserMessage("q1"), fantasy.NewUserMessage("too long")})
	if strings.Contains(partsText(done.Summary), LatestUserPrefix) {
		t.Fatal("oversized trailing user must not be inlined")
	}
}

func TestAutoCompactMidTurn(t *testing.T) {
	var seen []fantasy.Message
	m := &fakeModel{turns: []turn{
		text("a1", usage(850)),
		text("a2", usage(100)),
	}}
	a := &Agent{Model: m, Compaction: &Compaction{ContextWindow: 1000, Summarize: summarizeTo("S", &seen)}}
	j := &journal{}
	res, err := a.Run(context.Background(), Request{Messages: user("q1"), Record: j})
	if err != nil {
		t.Fatal(err)
	}
	// 本轮结束时 860 ≥ 800 触发压缩，会话只剩摘要。
	if len(j.compacts) != 1 || len(res.Messages) != 1 || res.ContextTokens != 50 {
		t.Fatalf("compacts=%d msgs=%d tokens=%d", len(j.compacts), len(res.Messages), res.ContextTokens)
	}
	if got := roles(seen); got != "user,assistant" {
		t.Fatalf("summarized %s", got)
	}

	res, err = a.Run(context.Background(), Request{Messages: append(res.Messages, fantasy.NewUserMessage("q2")), ContextTokens: res.ContextTokens, Record: j})
	if err != nil || len(j.compacts) != 1 {
		t.Fatalf("err=%v compacts=%d", err, len(j.compacts))
	}
	if got := roles(m.calls[1].Prompt); got != "user,user" {
		t.Fatalf("prompt after compaction %s", got)
	}
}

func TestCompactBeforeFirstStepFromCarriedTokens(t *testing.T) {
	m := &fakeModel{turns: []turn{text("a", usage(100))}}
	a := &Agent{Model: m, Compaction: &Compaction{ContextWindow: 1000, Threshold: 0.5, Summarize: summarizeTo("S", nil)}}
	msgs := []fantasy.Message{fantasy.NewUserMessage("old"), fantasy.NewUserMessage("new")}
	j := &journal{}
	if _, err := a.Run(context.Background(), Request{Messages: msgs, ContextTokens: 600, Record: j}); err != nil {
		t.Fatal(err)
	}
	if len(j.compacts) != 1 || len(m.calls[0].Prompt) != 1 || !strings.HasSuffix(partsText(m.calls[0].Prompt[0]), "oldnew") {
		t.Fatalf("compacts=%d prompt=%+v", len(j.compacts), m.calls[0].Prompt)
	}
	if len(j.tokens) != 1 || j.tokens[0] != 110 {
		t.Fatalf("tokens %v", j.tokens)
	}
}

func TestCompactionIneffective(t *testing.T) {
	m := &fakeModel{turns: []turn{func(fantasy.Call) []fantasy.StreamPart {
		return []fantasy.StreamPart{
			{Type: fantasy.StreamPartTypeToolCall, ID: "c1", ToolCallName: "echo", ToolCallInput: `{"msg":"x"}`},
			{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonToolCalls, Usage: usage(900)},
		}
	}}}
	var n atomic.Int32
	a := &Agent{Model: m, Tools: []fantasy.AgentTool{echoTool(&n)}, Compaction: &Compaction{ContextWindow: 1000, Summarize: summarizeTo("S", nil)}}
	msgs := []fantasy.Message{fantasy.NewUserMessage("old"), fantasy.NewUserMessage("new")}
	j := &journal{}
	if _, err := a.Run(context.Background(), Request{Messages: msgs, ContextTokens: 900, Record: j}); !errors.Is(err, ErrCompactionIneffective) {
		t.Fatalf("err=%v", err)
	}
	// 本步照常落库，调用不执行、补压缩无效的错误。
	if n.Load() != 0 || roles(j.msgs) != "assistant,tool" || errText(output(t, j.msgs[1], 0)) != ErrCompactionIneffective.Error() {
		t.Fatalf("executed=%d msgs=%s", n.Load(), roles(j.msgs))
	}
}

func TestCompactStopsAtPreviousSummary(t *testing.T) {
	c := &Compaction{ContextWindow: 1000, Summarize: summarizeTo("S2", nil)}
	prev := fantasy.NewUserMessage(SummaryPrefix + "S1")
	done, err := c.Compact(context.Background(), []fantasy.Message{prev, fantasy.NewUserMessage("q")})
	if err != nil {
		t.Fatal(err)
	}
	if got := partsText(done.Summary); got != SummaryPrefix+"S2"+LatestUserPrefix+"q" {
		t.Fatalf("summary %q", got)
	}
}

func TestTranscriptClips(t *testing.T) {
	got := Transcript([]fantasy.Message{fantasy.NewUserMessage(strings.Repeat("x", 100))}, 10)
	if !strings.Contains(got, "省略 90 字") {
		t.Fatalf("transcript %q", got)
	}
}
