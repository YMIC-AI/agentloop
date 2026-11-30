package mcptool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ymic-ai/agentloop/loop"
)

type addIn struct {
	A int `json:"a"`
	B int `json:"b"`
}

type addOut struct {
	Sum int `json:"sum"`
}

func newServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "calc", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add"},
		func(_ context.Context, _ *mcp.CallToolRequest, in addIn) (*mcp.CallToolResult, addOut, error) {
			return nil, addOut{Sum: in.A + in.B}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "fail"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "nope"}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "slow"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			for i := 1; i <= 3; i++ {
				req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: req.Params.GetProgressToken(), Progress: float64(i), Total: 3, Message: "working",
				})
				time.Sleep(20 * time.Millisecond) // 像真实的慢工具一样隔一会儿再报，通知是异步分发的
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "meta"},
		func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			b, _ := json.Marshal(req.Params.GetMeta())
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "hang"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		})
	return srv
}

func newConn(t *testing.T) *Conn {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := newServer().Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	c, err := Connect(context.Background(), ct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func tool(c *Conn, name string) *Tool {
	return New("calc", Def{MCPName: name, Name: "mcp_calc_" + name}, true,
		func(context.Context) (*Conn, error) { return c, nil })
}

func TestNewFromSpec(t *testing.T) {
	c := newConn(t)
	schema := `{"type":"object","properties":{"a":{"$ref":"#/$defs/n"},"b":{"$ref":"#/$defs/n"}},"required":["a","b"],"$defs":{"n":{"type":"integer"}}}`
	add := New("calc", Def{MCPName: "add", Name: "mcp_calc_add", Description: "加法", InputSchema: json.RawMessage(schema), Parallel: true}, true,
		func(context.Context) (*Conn, error) { return c, nil })
	info := add.Info()
	if info.Name != "mcp_calc_add" || info.Description != "加法" || !info.Parallel || len(info.Parameters) != 2 || len(info.Required) != 2 {
		t.Fatalf("info = %+v", info)
	}
	if _, ok := add.InputSchema()["$defs"]; !ok {
		t.Fatal("$defs dropped")
	}
	resp, err := add.Run(context.Background(), fantasy.ToolCall{Input: `{"a":2,"b":3}`})
	if err != nil || resp.IsError || resp.Content != `{"sum":5}` {
		t.Fatalf("add: %+v %v", resp, err)
	}
	if resp, _ := tool(c, "fail").Run(context.Background(), fantasy.ToolCall{Input: `{}`}); !resp.IsError || resp.Content != "nope" {
		t.Fatalf("fail: %+v", resp)
	}
	if resp, _ := tool(c, "gone").Run(context.Background(), fantasy.ToolCall{}); !resp.IsError {
		t.Fatalf("unknown tool: %+v", resp)
	}

	down := New("gone", Def{MCPName: "x", Name: "mcp_gone_x"}, true,
		func(context.Context) (*Conn, error) { return nil, errors.New("refused") })
	if resp, _ := down.Run(context.Background(), fantasy.ToolCall{}); !resp.IsError || !strings.Contains(resp.Content, "refused") {
		t.Fatalf("dial error = %+v", resp)
	}
}

func TestProgressRoutedToCallingContext(t *testing.T) {
	c := newConn(t)
	var mu sync.Mutex
	var got []loop.Progress
	ctx := loop.WithProgressReporter(context.Background(), func(p loop.Progress) {
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
	})
	resp, err := tool(c, "slow").Run(ctx, fantasy.ToolCall{Input: `{}`})
	if err != nil || resp.Content != "done" {
		t.Fatalf("run: %+v %v", resp, err)
	}
	mu.Lock()
	defer mu.Unlock()
	// SDK 异步分发通知，响应先到时最后几条会被丢（进度只是尽力而为）。
	if len(got) == 0 || got[0].Progress != 1 || got[0].Total != 3 || got[0].Message != "working" {
		t.Fatalf("progress = %+v", got)
	}
	if len(c.progress.subs) != 0 {
		t.Fatal("progress subscription leaked")
	}
}

func TestMetaFromContext(t *testing.T) {
	c := newConn(t)
	ctx := loop.WithMeta(context.Background(), map[string]any{
		"user-id": "u1", "progressToken": "evil", "io.modelcontextprotocol/clientInfo": "evil",
	})
	resp, err := tool(c, "meta").Run(ctx, fantasy.ToolCall{Input: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(resp.Content), &got); err != nil {
		t.Fatalf("%v: %s", err, resp.Content)
	}
	tok, _ := got["progressToken"].(string)
	if got["user-id"] != "u1" || !strings.HasPrefix(tok, "agentloop-") || got["io.modelcontextprotocol/clientInfo"] == "evil" {
		t.Fatalf("meta = %s", resp.Content)
	}
}

func TestTimeout(t *testing.T) {
	c := newConn(t)
	h := New("calc", Def{MCPName: "hang", Name: "hang", TimeoutMS: 50}, true, func(context.Context) (*Conn, error) { return c, nil })
	start := time.Now()
	if resp, _ := h.Run(context.Background(), fantasy.ToolCall{}); !resp.IsError || !strings.Contains(resp.Content, "timed out after 50ms") || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %+v after %v", resp, time.Since(start))
	}
	if d := New("calc", Def{MCPName: "hang"}, true, nil); d.timeout != DefaultTimeout {
		t.Fatalf("default timeout: %v", d.timeout)
	}
}

// 会话复用、headers 透传；server 重启后旧会话失效，自动换新会话重试，调用方无感。
func TestPoolHTTP(t *testing.T) {
	var mu sync.Mutex
	var auth []string
	srv := newServer()
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		mu.Lock()
		defer mu.Unlock()
		auth = append(auth, r.Header.Get("Authorization"))
		return srv
	}, nil)
	var cur http.Handler = h
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hh := cur
		mu.Unlock()
		hh.ServeHTTP(w, r)
	}))
	defer hs.Close()

	p := NewPool()
	defer p.Close()
	sv := Server{ID: "calc", URL: hs.URL, Headers: map[string]string{"Authorization": "Bearer x"}}
	add := New("calc", Def{MCPName: "add", Name: "add"}, true, p.Dialer(sv))
	call := func() fantasy.ToolResponse {
		resp, _ := add.Run(context.Background(), fantasy.ToolCall{Input: `{"a":1,"b":2}`})
		return resp
	}
	if r := call(); r.Content != `{"sum":3}` {
		t.Fatalf("first: %+v", r)
	}
	again := New("calc", Def{MCPName: "add", Name: "add"}, true, p.Dialer(sv))
	if r, _ := again.Run(context.Background(), fantasy.ToolCall{Input: `{"a":1,"b":1}`}); r.Content != `{"sum":2}` {
		t.Fatalf("second: %+v", r)
	}
	mu.Lock()
	for _, a := range auth {
		if a != "Bearer x" {
			t.Errorf("auth header %q", a)
		}
	}
	mu.Unlock()

	// 换一个 handler 相当于 server 重启，旧 session id 不再认识。
	mu.Lock()
	cur = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer() }, nil)
	mu.Unlock()
	if r := call(); r.Content != `{"sum":3}` {
		t.Fatalf("after server restart: %+v", r)
	}

	p.Reap(-time.Hour)
	if r := call(); r.Content != `{"sum":3}` {
		t.Fatalf("after reap: %+v", r)
	}
}

func TestListTools(t *testing.T) {
	srv := newServer()
	var lists atomic.Int32
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer hs.Close()
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				lists.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	p := NewPool()
	defer p.Close()
	ctx := context.Background()
	sv := Server{ID: "calc", URL: hs.URL}
	all, err := p.ListTools(ctx, sv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ListTools(ctx, sv); err != nil || lists.Load() != 1 {
		t.Fatalf("list not cached: %d %v", lists.Load(), err)
	}
	tools, err := p.Tools(ctx, sv, false)
	if err != nil || len(tools) != len(all) || lists.Load() != 1 {
		t.Fatalf("tools = %d of %d, %v", len(tools), len(all), err)
	}
	i := slices.IndexFunc(tools, func(t fantasy.AgentTool) bool { return t.Info().Name == "mcp_calc_add" })
	if i < 0 || !slices.Contains(tools[i].Info().Required, "a") {
		t.Fatalf("add = %+v", tools)
	}
	if r, _ := tools[i].Run(ctx, fantasy.ToolCall{Input: `{"a":1,"b":2}`}); r.Content != `{"sum":3}` {
		t.Fatalf("run add: %+v", r)
	}
	var list []*mcp.Tool

	mcp.AddTool(srv, &mcp.Tool{Name: "late"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return nil, nil, nil
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, err = p.ListTools(ctx, sv)
		if err == nil && len(list) == len(all)+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("list_changed not picked up: %d tools, %v", len(list), err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if got, err := Probe(ctx, hs.URL, nil, nil); err != nil || len(got) != len(all)+1 {
		t.Fatalf("probe = %d, %v", len(got), err)
	}
	if _, err := Probe(ctx, "http://127.0.0.1:1/mcp", nil, nil); err == nil {
		t.Fatal("unreachable server probed")
	}
}

func TestToResponse(t *testing.T) {
	png := []byte("\x89PNG")
	two := &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "see"},
		&mcp.ImageContent{Data: png, MIMEType: "image/png"},
		&mcp.ImageContent{Data: png, MIMEType: "image/png"},
		&mcp.ImageContent{Data: png, MIMEType: "image/svg+xml"},
		&mcp.AudioContent{Data: []byte("x"), MIMEType: "audio/wav"},
	}}
	r := toResponse(two, true)
	if r.Type != "image" || string(r.Data) != string(png) || !strings.HasPrefix(r.Content, "see\n") ||
		!strings.Contains(r.Content, "only the first image") || !strings.Contains(r.Content, "image/svg+xml") || !strings.Contains(r.Content, "[audio audio/wav") {
		t.Fatalf("with images: %+v", r)
	}
	if r := toResponse(two, false); r.Type != "text" || !strings.Contains(r.Content, "cannot view images") {
		t.Fatalf("without images: %+v", r)
	}
}

// JSON 响应超过 MaxResponse 时调用失败，换新会话后照常可用。
func TestResponseTooLarge(t *testing.T) {
	srv := newServer()
	mcp.AddTool(srv, &mcp.Tool{Name: "big"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("a", MaxResponse)}}}, nil, nil
		})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{JSONResponse: true}))
	defer hs.Close()
	p := NewPool()
	defer p.Close()
	sv := Server{ID: "s", URL: hs.URL}
	big := New("s", Def{Name: "big", MCPName: "big"}, true, p.Dialer(sv))
	if r, _ := big.Run(context.Background(), fantasy.ToolCall{Input: "{}"}); !r.IsError || !strings.Contains(r.Content, "exceeds 16 MiB") {
		t.Fatalf("big: %.200s", r.Content)
	}
	add := New("s", Def{Name: "add", MCPName: "add"}, true, p.Dialer(sv))
	if r, _ := add.Run(context.Background(), fantasy.ToolCall{Input: `{"a":1,"b":2}`}); r.IsError {
		t.Fatalf("after big: %s", r.Content)
	}
}

func TestHeadersKeepProtocol(t *testing.T) {
	var got http.Header
	rt := headerTransport{headers: map[string]string{"Content-Type": "text/plain", "X-Key": "k"}, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header
		return nil, errors.New("stop")
	})}
	req, _ := http.NewRequest("POST", "http://x/mcp", nil)
	req.Header.Set("Content-Type", "application/json")
	rt.RoundTrip(req)
	if got.Get("Content-Type") != "application/json" || got.Get("X-Key") != "k" {
		t.Fatalf("headers = %v", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// 调用在跑时不回收会话，也不被同一 server 的 tools/list 卡住。
func TestPoolBusy(t *testing.T) {
	srv := newServer()
	release := make(chan struct{})
	listing := make(chan struct{}, 1)
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				select {
				case listing <- struct{}{}:
					<-release
				default:
				}
			}
			return next(ctx, method, req)
		}
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer hs.Close()
	p := NewPool()
	defer p.Close()
	sv := Server{ID: "calc", URL: hs.URL}
	ctx := context.Background()

	go p.ListTools(ctx, sv)
	<-listing
	add := New("calc", Def{MCPName: "add", Name: "add"}, true, p.Dialer(sv))
	done := make(chan fantasy.ToolResponse, 1)
	go func() {
		r, _ := add.Run(ctx, fantasy.ToolCall{Input: `{"a":1,"b":2}`})
		done <- r
	}()
	select {
	case r := <-done:
		if r.Content != `{"sum":3}` {
			t.Fatalf("call during list: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call blocked by tools/list")
	}
	close(release)

	hang := New("calc", Def{MCPName: "slow", Name: "slow"}, true, p.Dialer(sv))
	conn, _ := p.Dialer(sv)(ctx)
	conn.inflight.Add(1)
	p.Reap(-time.Hour)
	if conn.closed.Load() {
		t.Fatal("reaped a session with a call in flight")
	}
	conn.inflight.Add(-1)
	p.Reap(-time.Hour)
	if !conn.closed.Load() {
		t.Fatal("idle session not reaped")
	}
	if r, _ := hang.Run(ctx, fantasy.ToolCall{Input: `{}`}); r.Content != "done" {
		t.Fatalf("after reap: %+v", r)
	}
}
