package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const protocol = 1

// cancel 后等这么久仍不结束就杀掉 agentloopd
const killAfter = 10 * time.Second

var ErrClosed = errors.New("agentloop: client is closed")

// ErrKilled 表示取消后 agentloopd 没在时限内结束而被强制结束，会话历史已丢失，需要重建 Client。
var ErrKilled = errors.New("agentloop: agentloopd killed after cancel timeout, session lost")

type Config struct {
	BaseURL         string      `json:"base_url"`
	APIKey          string      `json:"api_key"`
	Model           string      `json:"model"`
	System          string      `json:"system,omitempty"`
	MaxOutputTokens int64       `json:"max_output_tokens,omitempty"`
	ContextWindow   int64       `json:"context_window,omitempty"`
	MCPServers      []MCPServer `json:"mcp_servers,omitempty"`
}

type MCPServer struct {
	ID      string            `json:"id"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

type Result struct {
	Text          string `json:"text,omitempty"`
	Steps         int    `json:"steps,omitempty"`
	StopReason    string `json:"stop_reason,omitempty"`
	Usage         Usage  `json:"usage"`
	ContextTokens int64  `json:"context_tokens,omitempty"`
}

type Event struct {
	Type       string  `json:"type"`
	MessageID  string  `json:"message_id,omitempty"`
	Delta      string  `json:"delta,omitempty"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	ToolName   string  `json:"tool_name,omitempty"`
	Output     string  `json:"output,omitempty"`
	IsError    bool    `json:"is_error,omitempty"`
	Text       string  `json:"text,omitempty"`
	Progress   float64 `json:"progress,omitempty"`
	Total      float64 `json:"total,omitempty"`
	Metadata   string  `json:"metadata,omitempty"`
}

type Usage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
}

type message struct {
	Type     string  `json:"type"`
	Protocol int     `json:"protocol"`
	Event    *Event  `json:"event"`
	Result   *Result `json:"result"`
	Error    string  `json:"error"`
}

// Client 是一个内存中的会话，背后是一个 agentloopd 子进程。
type Client struct {
	runSem chan struct{} // 容量 1，串行化 Run，排队时也能被 ctx 打断

	writeMu sync.Mutex
	stdin   io.WriteCloser
	enc     *json.Encoder

	dec    *json.Decoder
	cmd    *exec.Cmd
	stderr *tail
	exited chan struct{}

	closeOnce sync.Once
	closed    atomic.Bool
	killed    atomic.Bool
}

// New 启动 agentloopd 并加载 MCP 工具；ctx 只管启动过程。
func New(ctx context.Context, config Config) (*Client, error) {
	path, err := daemonPath()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path)
	hideWindow(cmd)
	cmd.Stdout = stdoutW
	c := &Client{cmd: cmd, stderr: &tail{}, exited: make(chan struct{}), dec: json.NewDecoder(stdoutR), runSem: make(chan struct{}, 1)}
	cmd.Stderr = c.stderr
	if c.stdin, err = cmd.StdinPipe(); err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	c.enc = json.NewEncoder(c.stdin)
	if err := cmd.Start(); err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return nil, fmt.Errorf("agentloop: start %s: %w", path, err)
	}
	stdoutW.Close()
	go func() {
		cmd.Wait()
		stdoutR.Close()
		close(c.exited)
	}()

	stop := context.AfterFunc(ctx, c.kill)
	ready, err := c.handshake(config)
	if err == nil && ready.Error != "" {
		err = errors.New(ready.Error)
	}
	// stop 返回 false 说明 kill 已触发，握手成功也不能交出去
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return c, nil
}

func (c *Client) handshake(config Config) (message, error) {
	if err := c.send(map[string]any{"op": "init", "config": config}); err != nil {
		return message{}, err
	}
	var m message
	if err := c.read(&m); err != nil {
		return message{}, err
	}
	if m.Type != "ready" || m.Protocol != protocol {
		return message{}, fmt.Errorf("agentloop: agentloopd protocol %d, want %d", m.Protocol, protocol)
	}
	return m, nil
}

// Run 跑一轮对话，onEvent 实时收到增量事件（可为 nil）。
// ctx 取消后返回 ctx.Err()，本轮已产生的消息仍留在会话历史里。
func (c *Client) Run(ctx context.Context, prompt string, onEvent func(Event)) (Result, error) {
	select {
	case c.runSem <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	defer func() { <-c.runSem }()
	// 已取消就不发 run，否则 prompt 会进历史
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := c.send(map[string]any{"op": "run", "prompt": prompt}); err != nil {
		return Result{}, err
	}

	watchDone := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-finished:
		case <-ctx.Done():
			c.send(map[string]any{"op": "cancel"})
			select {
			case <-finished:
			case <-time.After(killAfter):
				c.kill()
			}
		}
	}()
	defer func() {
		close(finished)
		<-watchDone
	}()

	for {
		var m message
		if err := c.read(&m); err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return Result{}, err
		}
		switch m.Type {
		case "event":
			if onEvent != nil && m.Event != nil {
				onEvent(*m.Event)
			}
		case "done":
			var res Result
			if m.Result != nil {
				res = *m.Result
			}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if c.closed.Load() {
				return res, ErrClosed
			}
			if m.Error != "" {
				return res, errors.New(m.Error)
			}
			return res, nil
		}
	}
}

// Close 结束会话；不等正在进行的 Run，后者会返回 ErrClosed。
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.writeMu.Lock()
		c.stdin.Close()
		c.writeMu.Unlock()
		select {
		case <-c.exited:
		case <-time.After(killAfter):
			c.kill()
			<-c.exited
		}
	})
	return nil
}

func (c *Client) kill() {
	c.killed.Store(true)
	c.cmd.Process.Kill()
}

func (c *Client) send(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.enc.Encode(v); err != nil {
		return c.exitErr()
	}
	return nil
}

func (c *Client) read(m *message) error {
	if err := c.dec.Decode(m); err != nil {
		return c.exitErr()
	}
	return nil
}

func (c *Client) exitErr() error {
	// 读写失败说明 agentloopd 已退出或正被 Close 结束
	<-c.exited
	if c.closed.Load() {
		return ErrClosed
	}
	if c.killed.Load() {
		return ErrKilled
	}
	if s := c.stderr.String(); s != "" {
		return fmt.Errorf("agentloop: agentloopd exited (%s): %s", c.cmd.ProcessState, s)
	}
	return fmt.Errorf("agentloop: agentloopd exited (%s)", c.cmd.ProcessState)
}

// tail 只保留 agentloopd stderr 的最后 4KB，用于报错。
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - 4096; n > 0 {
		t.buf = append(t.buf[:0], t.buf[n:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
