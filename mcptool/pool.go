package mcptool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server 是一个 Streamable HTTP 的 MCP server；ID 进 tool 名（见 ToolName），Headers 每个请求都带上。
type Server struct {
	ID      string
	URL     string
	Headers map[string]string
}

// Pool 管理 MCP 会话：按需建立，断开或空闲后重建；以 server 的 id+url+headers 为键，配置没变的会话一直复用。
type Pool struct {
	Client *http.Client // nil 用默认客户端
	mu     sync.Mutex
	conns  map[string]*pooled
}

// pooled 的 mu 只护字段与建连，tools/list 与工具调用都在锁外。
type pooled struct {
	mu    sync.Mutex
	c     *Conn
	tools []*mcp.Tool
	from  *Conn  // tools 取自哪个会话
	gen   uint64 // 取 tools 时该会话的 list_changed 计数
}

func NewPool() *Pool { return &Pool{conns: map[string]*pooled{}} }

func serverKey(s Server) string {
	h, _ := json.Marshal(s.Headers)
	return s.ID + "\x00" + s.URL + "\x00" + string(h)
}

func (p *Pool) entry(s Server) *pooled {
	key := serverKey(s)
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.conns[key]
	if !ok {
		c = &pooled{}
		p.conns[key] = c
	}
	return c
}

func (p *Pool) conn(ctx context.Context, s Server, c *pooled) (*Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.c != nil && !c.c.closed.Load() {
		c.c.touch()
		return c.c, nil
	}
	nc, err := ConnectHTTP(ctx, s.URL, s.Headers, p.Client)
	if err != nil {
		return nil, err
	}
	c.c = nc
	go func() {
		nc.Wait()
		c.mu.Lock()
		if c.c == nc {
			c.c = nil
		}
		c.mu.Unlock()
	}()
	return nc, nil
}

func (p *Pool) Dialer(s Server) func(context.Context) (*Conn, error) {
	return func(ctx context.Context) (*Conn, error) {
		return p.conn(ctx, s, p.entry(s))
	}
}

// ListTools 返回 server 的全量 tools/list，同一会话内缓存，换会话或收到 list_changed 后重取。
func (p *Pool) ListTools(ctx context.Context, s Server) ([]*mcp.Tool, error) {
	c := p.entry(s)
	conn, err := p.conn(ctx, s, c)
	if err != nil {
		return nil, err
	}
	gen := conn.listGen.Load()
	c.mu.Lock()
	if c.from == conn && c.gen == gen {
		tools := c.tools
		c.mu.Unlock()
		return tools, nil
	}
	c.mu.Unlock()
	var tools []*mcp.Tool
	for t, err := range conn.Tools(ctx, nil) {
		if err != nil {
			// 与工具调用一致：server 重启后旧会话被拒，关掉让下次换新会话。
			if errors.Is(err, mcp.ErrSessionMissing) {
				conn.Close()
			}
			return nil, err
		}
		tools = append(tools, t)
	}
	c.mu.Lock()
	c.tools, c.from, c.gen = tools, conn, gen
	c.mu.Unlock()
	return tools, nil
}

// Tools 把 server 的全部 tool 按默认定义（NewDef）转成 AgentTool；images 见 New。
func (p *Pool) Tools(ctx context.Context, s Server, images bool) ([]fantasy.AgentTool, error) {
	list, err := p.ListTools(ctx, s)
	if err != nil {
		return nil, err
	}
	dial := p.Dialer(s)
	out := make([]fantasy.AgentTool, 0, len(list))
	for _, t := range list {
		d, err := NewDef(s.ID, t)
		if err != nil {
			return nil, err
		}
		out = append(out, New(s.ID, d, images, dial))
	}
	return out, nil
}

// Probe 建会话并拉全量 tools/list 后关闭，用来确认 server 可用。
func Probe(ctx context.Context, url string, headers map[string]string, client *http.Client) ([]*mcp.Tool, error) {
	c, err := ConnectHTTP(ctx, url, headers, client)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var tools []*mcp.Tool
	for t, err := range c.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// Reap 关掉 idle 以上没用过、也没有调用在跑的会话，下次调用再建。
func (p *Pool) Reap(idle time.Duration) {
	before := time.Now().Add(-idle).UnixNano()
	p.closeIf(func(c *Conn) bool { return c.inflight.Load() == 0 && c.used.Load() < before })
}

// Close 关掉全部会话，执行中的调用随之失败。
func (p *Pool) Close() { p.closeIf(func(*Conn) bool { return true }) }

// closeIf 在锁外关会话：SDK 的 Close 要等 DELETE（最多 5s）。
func (p *Pool) closeIf(f func(*Conn) bool) {
	var drop []*Conn
	p.mu.Lock()
	for _, c := range p.conns {
		c.mu.Lock()
		if c.c != nil && f(c.c) {
			drop = append(drop, c.c)
			c.c = nil
		}
		c.mu.Unlock()
	}
	p.mu.Unlock()
	for _, c := range drop {
		c.Close()
	}
}
