// Package daemon 是公开 Go SDK 背后的 agentloopd：一个进程一个会话，经 stdin/stdout 的 JSON 行通信。
package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/mcptool"
)

type MCPServer struct {
	ID      string            `json:"id"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

type Config struct {
	BaseURL         string      `json:"base_url"`
	APIKey          string      `json:"api_key"`
	Model           string      `json:"model"`
	System          string      `json:"system,omitempty"`
	MaxOutputTokens int64       `json:"max_output_tokens,omitempty"`
	ContextWindow   int64       `json:"context_window,omitempty"` // >0 时接近上限自动压缩
	MCPServers      []MCPServer `json:"mcp_servers,omitempty"`
}

type Result struct {
	Text          string          `json:"text,omitempty"`
	Steps         int             `json:"steps,omitempty"`
	StopReason    loop.StopReason `json:"stop_reason,omitempty"`
	Usage         fantasy.Usage   `json:"usage"`
	ContextTokens int64           `json:"context_tokens,omitempty"`
}

type Engine struct {
	agent    *loop.Agent
	pool     *mcptool.Pool
	messages []fantasy.Message
	tokens   int64
}

func New(ctx context.Context, config Config) (*Engine, error) {
	if strings.TrimSpace(config.Model) == "" {
		return nil, errors.New("model is required")
	}
	provider, err := openaicompat.New(
		openaicompat.WithBaseURL(config.BaseURL),
		openaicompat.WithAPIKey(config.APIKey),
	)
	if err != nil {
		return nil, fmt.Errorf("create provider: %w", err)
	}
	model, err := provider.LanguageModel(ctx, config.Model)
	if err != nil {
		return nil, fmt.Errorf("create model: %w", err)
	}
	pool := mcptool.NewPool()
	var tools []fantasy.AgentTool
	// 重名要在这里报，否则之后每次 Run 都会失败
	names := map[string]string{}
	for _, server := range config.MCPServers {
		serverTools, err := pool.Tools(ctx, mcptool.Server{ID: server.ID, URL: server.URL, Headers: server.Headers}, false)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("load MCP tools from %q: %w", server.ID, err)
		}
		for _, t := range serverTools {
			name := t.Info().Name
			if prev, dup := names[name]; dup {
				pool.Close()
				return nil, fmt.Errorf("duplicate tool name %q from MCP servers %q and %q", name, prev, server.ID)
			}
			names[name] = server.ID
		}
		tools = append(tools, serverTools...)
	}
	agent := &loop.Agent{Model: model, System: config.System, Tools: tools}
	if config.MaxOutputTokens > 0 {
		agent.Call.MaxOutputTokens = &config.MaxOutputTokens
	}
	if config.ContextWindow > 0 {
		agent.Compaction = &loop.Compaction{ContextWindow: config.ContextWindow, Summarize: loop.Summarizer(model, nil, "")}
	}
	return &Engine{agent: agent, pool: pool}, nil
}

// Run 出错或取消时，已产生的消息仍留在历史里（工具调用的副作用已经发生），下一轮由 loop.Repair 补齐；
// 模型没产出任何消息就不写回，免得触发 400 的 prompt 留在历史里让之后每轮都失败。
func (e *Engine) Run(ctx context.Context, prompt string, emit func(loop.Event)) (Result, error) {
	if strings.TrimSpace(prompt) == "" {
		return Result{}, errors.New("prompt is required")
	}
	res, err := e.agent.Run(ctx, loop.Request{
		Messages:      append(slices.Clip(e.messages), fantasy.NewUserMessage(prompt)),
		ContextTokens: e.tokens,
		Emit:          emit,
	})
	if res == nil {
		return Result{}, err
	}
	if n := len(res.Messages); err != nil && n > 0 && res.Messages[n-1].Role == fantasy.MessageRoleUser {
		return Result{Usage: res.Usage}, err
	}
	e.messages, e.tokens = res.Messages, res.ContextTokens
	out := Result{Steps: res.Steps, StopReason: res.StopReason, Usage: res.Usage, ContextTokens: res.ContextTokens}
	if n := len(res.Messages); n > 0 && res.Messages[n-1].Role == fantasy.MessageRoleAssistant {
		out.Text = loop.TextOf(res.Messages[n-1])
	}
	return out, err
}

func (e *Engine) Close() { e.pool.Close() }
