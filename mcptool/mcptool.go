// Package mcptool 把 MCP server 的 tool 适配成 fantasy.AgentTool：Connect / ConnectHTTP 建会话，Pool 管理会话与 tools/list 缓存。
package mcptool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ymic-ai/agentloop/loop"
)

// Conn 是一个 MCP 会话；progress 按 token 把进度通知路由回发起调用的 ctx。
type Conn struct {
	*mcp.ClientSession
	progress *router
	closed   atomic.Bool
	listGen  *atomic.Uint64 // 每收到一次 tools/list_changed 加一
	inflight atomic.Int32
	used     atomic.Int64 // unix 纳秒，调用开始与结束时更新，供 Pool.Reap 判断空闲
}

func (c *Conn) touch() { c.used.Store(time.Now().UnixNano()) }

func (c *Conn) Close() error {
	c.closed.Store(true)
	return c.ClientSession.Close()
}

type router struct {
	mu   sync.Mutex
	next uint64
	subs map[string]func(*mcp.ProgressNotificationParams)
}

func (r *router) watch(f func(*mcp.ProgressNotificationParams)) (token string, done func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	token = fmt.Sprintf("agentloop-%d", r.next)
	r.subs[token] = f
	return token, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.subs, token)
	}
}

func (r *router) dispatch(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
	token, _ := req.Params.ProgressToken.(string)
	r.mu.Lock()
	f := r.subs[token]
	r.mu.Unlock()
	if f != nil {
		f(req.Params)
	}
}

func Connect(ctx context.Context, t mcp.Transport) (*Conn, error) {
	r := &router{subs: map[string]func(*mcp.ProgressNotificationParams){}}
	gen := &atomic.Uint64{}
	c := mcp.NewClient(&mcp.Implementation{Name: "agentloop", Version: "0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: r.dispatch,
		ToolListChangedHandler:      func(context.Context, *mcp.ToolListChangedRequest) { gen.Add(1) },
	})
	cs, err := c.Connect(ctx, t, nil)
	if err != nil {
		return nil, err
	}
	conn := &Conn{ClientSession: cs, progress: r, listGen: gen}
	conn.touch()
	return conn, nil
}

// MaxResponse 是单个 JSON 响应体的上限，与 SDK 对单个 SSE 事件的上限一致（SDK 对 JSON 响应不限）；超了读失败、会话作废。
const MaxResponse = 16 << 20

// ConnectHTTP 用 Streamable HTTP 建立会话，headers 每个请求都带上（各 server 自己的鉴权），不覆盖 SDK 设的协议头。
func ConnectHTTP(ctx context.Context, endpoint string, headers map[string]string, client *http.Client) (*Conn, error) {
	if client == nil {
		client = &http.Client{}
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c := *client
	c.Transport = headerTransport{base: base, headers: headers}
	return Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &c})
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		if r.Header.Get(k) == "" {
			r.Header.Set(k, v)
		}
	}
	resp, err := h.base.RoundTrip(r)
	// SSE（含常驻的 GET 流）由 SDK 按事件限长，这里只限 JSON 响应。
	if err == nil && !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body = &capBody{ReadCloser: resp.Body, left: MaxResponse}
	}
	return resp, err
}

var ErrResponseTooLarge = fmt.Errorf("mcp: response exceeds %d MiB and was dropped; ask for less data (pagination, filters)", MaxResponse>>20)

type capBody struct {
	io.ReadCloser
	left int64
}

func (b *capBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, ErrResponseTooLarge
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

var invalidNameChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// ToolName 是 MCP tool 默认暴露给模型的名字。
func ToolName(server, tool string) string {
	n := invalidNameChars.ReplaceAllString("mcp_"+server+"_"+tool, "_")
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// Def 是一个 tool 的生效定义：MCPName 是 server 上的原名，Name 是给模型的名字。
type Def struct {
	MCPName     string
	Name        string
	Description string
	InputSchema json.RawMessage
	Parallel    bool
	TimeoutMS   uint32
}

// NewDef 按 tools/list 里的一项生成默认定义：名字见 ToolName，描述与 schema 照 server 给的，串行、默认超时。
func NewDef(server string, t *mcp.Tool) (Def, error) {
	schema, err := json.Marshal(t.InputSchema)
	if err != nil {
		return Def{}, fmt.Errorf("mcp server %s tool %s: bad input schema: %w", server, t.Name, err)
	}
	return Def{MCPName: t.Name, Name: ToolName(server, t.Name), Description: t.Description, InputSchema: schema}, nil
}

type Tool struct {
	server  string
	def     Def
	info    fantasy.ToolInfo
	images  bool
	dial    func(context.Context) (*Conn, error)
	timeout time.Duration
	opts    fantasy.ProviderOptions
}

// DefaultTimeout 是没给 TimeoutMS 时整次调用的超时。
const DefaultTimeout = 20 * time.Second

// New 按定义构造 tool；images 为假时结果里的图片换成文字说明（模型看不了图）；dial 在每次调用时取会话（见 Pool）。
func New(server string, def Def, images bool, dial func(context.Context) (*Conn, error)) *Tool {
	t := &Tool{server: server, def: def, images: images, dial: dial, timeout: time.Duration(def.TimeoutMS) * time.Millisecond}
	if t.timeout == 0 {
		t.timeout = DefaultTimeout
	}
	t.info = fantasy.ToolInfo{Name: def.Name, Description: def.Description, Parameters: map[string]any{}, Parallel: def.Parallel}
	if s := t.InputSchema(); s != nil {
		if p, ok := s["properties"].(map[string]any); ok {
			t.info.Parameters = p
		}
		if r, ok := s["required"].([]any); ok {
			for _, v := range r {
				if s, ok := v.(string); ok {
					t.info.Required = append(t.info.Required, s)
				}
			}
		}
	}
	return t
}

func (t *Tool) ProviderOptions() fantasy.ProviderOptions     { return t.opts }
func (t *Tool) SetProviderOptions(o fantasy.ProviderOptions) { t.opts = o }

func (t *Tool) Info() fantasy.ToolInfo { return t.info }

// Server 是 tool 所属 server 的 id。
func (t *Tool) Server() string { return t.server }

func (t *Tool) Def() Def { return t.def }

// InputSchema 返回 server 给的完整 schema（含 $defs 等），实现 loop.SchemaTool；每次返回新的 map。
func (t *Tool) InputSchema() map[string]any {
	var m map[string]any
	if len(t.def.InputSchema) == 0 || json.Unmarshal(t.def.InputSchema, &m) != nil {
		return nil
	}
	return m
}

func (t *Tool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args map[string]any
	if strings.TrimSpace(call.Input) != "" {
		if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
			return fantasy.NewTextErrorResponse("invalid parameters: " + err.Error()), nil
		}
	}
	res, err := t.Call(ctx, args)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	return toResponse(res, t.images), nil
}

// Call 调一次 tool，返回 server 的原样结果：_meta 取自 ctx（协议保留键除外），整次调用限时 timeout_ms，会话已失效时换新会话重试一次。
func (t *Tool) Call(ctx context.Context, args any) (*mcp.CallToolResult, error) {
	params := &mcp.CallToolParams{Name: t.def.MCPName, Arguments: args}
	if meta := loop.MetaFrom(ctx); len(meta) > 0 {
		m := make(mcp.Meta, len(meta))
		for k, v := range meta {
			// 协议保留键由 SDK 填写，不允许业务覆盖。
			if !strings.HasPrefix(k, "io.modelcontextprotocol/") && k != "progressToken" {
				m[k] = v
			}
		}
		params.SetMeta(m)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, t.timeout, errTimeout)
	defer cancel()
	res, err := t.call(ctx, params)
	// server 重启后旧会话被 404 拒掉，请求没执行，换新会话重试一次。
	if errors.Is(err, mcp.ErrSessionMissing) {
		res, err = t.call(ctx, params)
	}
	if err != nil && context.Cause(ctx) == errTimeout {
		err = fmt.Errorf("mcp: call timed out after %s", t.timeout)
	}
	return res, err
}

var errTimeout = errors.New("mcp: call timed out")

func (t *Tool) call(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	conn, err := t.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp server %s unavailable: %w", t.server, err)
	}
	token, done := conn.progress.watch(func(p *mcp.ProgressNotificationParams) {
		loop.ReportProgress(ctx, loop.Progress{Message: p.Message, Progress: p.Progress, Total: p.Total})
	})
	defer done()
	conn.inflight.Add(1)
	defer func() {
		conn.touch()
		conn.inflight.Add(-1)
	}()
	params.SetProgressToken(token)
	res, err := conn.CallTool(ctx, params)
	// 会话已作废（server 重启、响应超限等）：同步关掉，下次调用直接换新会话。SDK 用 %v 包装读响应的错误，超限只能按文本认。
	if err != nil && (errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed) || strings.Contains(err.Error(), ErrResponseTooLarge.Error())) {
		conn.Close()
	}
	return res, err
}

const maxResultImage = 3 << 20

// toResponse 把 MCP 结果折成一个 ToolResponse：文字拼接（超长由 loop 统一截断存档），至多一张常见格式的图片（模型能看图时），其余媒体换成文字说明。
func toResponse(res *mcp.CallToolResult, images bool) fantasy.ToolResponse {
	var texts []string
	var image *mcp.ImageContent
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			texts = append(texts, v.Text)
		case *mcp.ImageContent:
			switch {
			case !images:
				texts = append(texts, fmt.Sprintf("[image %s omitted: this model cannot view images]", v.MIMEType))
			case !viewableImage(v.MIMEType) || len(v.Data) == 0 || len(v.Data) > maxResultImage:
				texts = append(texts, fmt.Sprintf("[image %s of %d bytes omitted: only png/jpeg/gif/webp up to %d bytes are shown]", v.MIMEType, len(v.Data), maxResultImage))
			case image != nil:
				texts = append(texts, fmt.Sprintf("[image %s omitted: only the first image is shown]", v.MIMEType))
			default:
				image = v
			}
		case *mcp.AudioContent:
			texts = append(texts, fmt.Sprintf("[audio %s of %d bytes omitted]", v.MIMEType, len(v.Data)))
		case *mcp.EmbeddedResource:
			if v.Resource != nil && v.Resource.Text != "" {
				texts = append(texts, v.Resource.Text)
			} else if v.Resource != nil {
				texts = append(texts, fmt.Sprintf("[resource %s %s]", v.Resource.URI, v.Resource.MIMEType))
			}
		case *mcp.ResourceLink:
			texts = append(texts, fmt.Sprintf("[resource link %s %s]", v.URI, v.Name))
		default:
			if b, err := json.Marshal(c); err == nil {
				texts = append(texts, string(b))
			}
		}
	}
	if len(texts) == 0 && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			texts = append(texts, string(b))
		}
	}
	text := strings.Join(texts, "\n")
	if res.IsError {
		return fantasy.NewTextErrorResponse(text)
	}
	if image != nil {
		r := fantasy.NewImageResponse(image.Data, image.MIMEType)
		r.Content = text
		return r
	}
	return fantasy.NewTextResponse(text)
}

func viewableImage(mt string) bool {
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}
