package session_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ymic-ai/agentloop/agui"
	"github.com/ymic-ai/agentloop/internal/memstore"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/mcptool"
	"github.com/ymic-ai/agentloop/session"
)

// AGENTLOOP_TEST_LLM="baseURL|key|model"（openai-compat）：真模型 + 内存 Store + 本地 MCP server，
// 跑工具轮、续聊、手动压缩、压缩后续聊，事件经 agui 翻译并校验成对。
func TestRunnerLive(t *testing.T) {
	cfg := strings.Split(os.Getenv("AGENTLOOP_TEST_LLM"), "|")
	if len(cfg) != 3 {
		t.Skip("AGENTLOOP_TEST_LLM not set")
	}
	ctx := context.Background()
	p, err := openaicompat.New(openaicompat.WithBaseURL(cfg[0]), openaicompat.WithAPIKey(cfg[1]))
	if err != nil {
		t.Fatal(err)
	}
	model, err := p.LanguageModel(ctx, cfg[2])
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var lastUser atomic.Value
	srv := mcp.NewServer(&mcp.Implementation{Name: "calc", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add", Description: "两个整数相加"}, func(_ context.Context, req *mcp.CallToolRequest, in struct {
		A int `json:"a"`
		B int `json:"b"`
	}) (*mcp.CallToolResult, struct {
		Sum int `json:"sum"`
	}, error) {
		calls.Add(1)
		lastUser.Store(req.Params.GetMeta()["user-id"])
		return nil, struct {
			Sum int `json:"sum"`
		}{in.A + in.B}, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer hs.Close()
	pool := mcptool.NewPool()
	defer pool.Close()
	tools, err := pool.Tools(ctx, mcptool.Server{ID: "calc", URL: hs.URL}, false)
	if err != nil {
		t.Fatal(err)
	}

	a := &loop.Agent{
		Model:      model,
		System:     "你是计算助手。做加法必须调用 mcp_calc_add 工具，不要心算。回答尽量简短。",
		Tools:      tools,
		Compaction: &loop.Compaction{ContextWindow: 128_000, Summarize: loop.Summarizer(model, nil, "")},
	}
	st := memstore.New()
	r := session.New(a, st)
	ends := make(chan session.RunEnd, 4)
	compacted := make(chan error, 1)
	r.OnRunEnd(func(_ string, e session.RunEnd) { ends <- e })
	r.OnCompactEnd = func(_ string, err error) { compacted <- err }
	events, unsub := r.Subscribe("live")
	defer unsub()
	defer r.Close(ctx)

	tr := agui.Codec{}.NewTranslator("live")
	var out []agui.Event
	types := map[loop.EventType]int{}
	drain := func() {
		for len(events) > 0 {
			e := <-events
			types[e.Type]++
			out = append(out, tr.Translate(e)...)
		}
	}
	ask := func(q, want string) {
		t.Helper()
		if _, err := r.Send("live", session.Entry{Message: fantasy.NewUserMessage(q), Meta: map[string]any{"user-id": "tester"}}); err != nil {
			t.Fatal(err)
		}
		var e session.RunEnd
		select {
		case e = <-ends:
		case <-time.After(3 * time.Minute):
			t.Fatal("run did not end")
		}
		drain()
		if e.Err != nil {
			t.Fatal(e.Err)
		}
		answer := strings.Join(e.Texts, "\n")
		t.Logf("Q: %s\nA: %s\nsteps=%d usage=%+v ctx=%d", q, answer, e.Result.Steps, e.Result.Usage, e.Result.ContextTokens)
		if !strings.Contains(answer, want) || e.LastID == "" {
			t.Fatalf("answer %q (last %q) does not contain %q", answer, e.LastID, want)
		}
	}

	ask("用 add 算 17+25。", "42")
	ask("结果再加 100 是多少？", "142")

	if calls.Load() < 2 || lastUser.Load() != "tester" {
		t.Fatalf("mcp calls %d, user-id %v", calls.Load(), lastUser.Load())
	}
	t.Logf("events: %v", types)
	if types[loop.EventToolCallStart] < 2 || types[loop.EventTextDelta] == 0 || types[session.EventUserMessage] != 2 || types[loop.EventToolResult] < 2 {
		t.Fatalf("events: %v", types)
	}
	checkPaired(t, out)

	if _, err := r.Send("live", session.Entry{Command: session.CmdCompact}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-compacted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("compaction did not end")
	}
	msgs, tokens, err := st.Load(ctx, "live")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || tokens <= 0 {
		t.Fatalf("after compact: %d messages, tokens %d", len(msgs), tokens)
	}
	t.Logf("summary (%d tokens):\n%s", tokens, loop.Transcript(msgs, 0))

	ask("我们最早算的那道加法，结果是多少？只回答数字。", "42")
	checkPaired(t, out)
}

// checkPaired 校验 AG-UI 事件：RUN 不嵌套，消息与工具调用的 START/END 成对且在 RUN 之内。
func checkPaired(t *testing.T, evs []agui.Event) {
	t.Helper()
	open := map[string]bool{}
	inRun := false
	for i, ev := range evs {
		var e map[string]any
		b, _ := json.Marshal(ev)
		json.Unmarshal(b, &e)
		typ, _ := e["type"].(string)
		key := func(f string) string { s, _ := e[f].(string); return s }
		switch typ {
		case "RUN_STARTED":
			if inRun {
				t.Fatalf("#%d nested run", i)
			}
			inRun = true
		case "RUN_FINISHED", "RUN_ERROR":
			if !inRun || len(open) > 0 {
				t.Fatalf("#%d %s with open %v", i, typ, open)
			}
			inRun = false
		case "TEXT_MESSAGE_START", "REASONING_START", "TOOL_CALL_START":
			k := typ[:strings.LastIndex(typ, "_")] + key("messageId") + key("toolCallId")
			if !inRun || open[k] {
				t.Fatalf("#%d bad %s", i, typ)
			}
			open[k] = true
		case "TEXT_MESSAGE_END", "REASONING_END", "TOOL_CALL_END":
			k := typ[:strings.LastIndex(typ, "_")] + key("messageId") + key("toolCallId")
			if !open[k] {
				t.Fatalf("#%d %s without start", i, typ)
			}
			delete(open, k)
		}
	}
	if inRun {
		t.Fatal("run not finished")
	}
}
