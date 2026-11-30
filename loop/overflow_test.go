package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"charm.land/fantasy"
)

func TestClip(t *testing.T) {
	var b strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	s := b.String()
	out := Clip(s, "/work/x.txt")
	if Oversized(out) || !strings.HasPrefix(out, "line 0\n") || !strings.HasSuffix(out, "line 4999\n") ||
		!strings.Contains(out, "lines truncated, full output: /work/x.txt]") {
		t.Fatalf("lines: %d bytes, %d lines\n%.200s", len(out), strings.Count(out, "\n"), out)
	}
	wide := strings.Repeat("字", 40000)
	out = Clip(wide, "")
	if Oversized(out) || !strings.Contains(out, "bytes truncated] ...") || !strings.HasPrefix(out, "字") || !strings.HasSuffix(out, "字") {
		t.Fatalf("one wide line: %d bytes %.100q", len(out), out)
	}
	if Oversized(strings.Repeat("a\n", MaxResultLines-1)) || !Oversized(strings.Repeat("a\n", MaxResultLines)) || !Oversized(strings.Repeat("a", MaxResultBytes+1)) {
		t.Fatal("Oversized bounds")
	}
}

func TestOverflowSpilled(t *testing.T) {
	big := strings.Repeat("x\n", 3000)
	tool := fantasy.NewAgentTool("big", "big", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse(big), nil
	})
	bad := fantasy.NewAgentTool("bad", "big error", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextErrorResponse(big), nil
	})
	run := func(spill func(context.Context, string) (string, error)) fantasy.Message {
		m := &fakeModel{turns: []turn{toolCalls(fantasy.FinishReasonToolCalls, tc{"c1", "big", `{}`}, tc{"c2", "bad", `{}`}), text("ok")}}
		a := &Agent{Model: m, Tools: []fantasy.AgentTool{tool, bad}, Spill: spill}
		res, err := a.Run(context.Background(), Request{Messages: user("go")})
		if err != nil {
			t.Fatal(err)
		}
		return res.Messages[2]
	}
	var saved []string
	tm := run(func(_ context.Context, s string) (string, error) { saved = append(saved, s); return "/work/s.txt", nil })
	txt, _ := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](output(t, tm, 0))
	if len(saved) != 2 || saved[0] != big || !strings.Contains(txt.Text, "full output: /work/s.txt") || !strings.Contains(errText(output(t, tm, 1)), "full output: /work/s.txt") {
		t.Fatalf("saved %d, text %.100q", len(saved), txt.Text)
	}
	tm = run(func(context.Context, string) (string, error) { return "", errors.New("disk full") })
	if e := errText(output(t, tm, 1)); !strings.Contains(e, "lines truncated] ...") || Oversized(e) {
		t.Fatalf("spill failed: %.100q", e)
	}
	tm = run(nil)
	if e := errText(output(t, tm, 1)); !strings.Contains(e, "lines truncated] ...") {
		t.Fatalf("no spill: %.100q", e)
	}
}
