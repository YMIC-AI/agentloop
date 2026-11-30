// Package loop 是 ReAct 主循环，移植自 fantasy agent.go，一次 Run 驱动一个会话的一轮。
package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"charm.land/fantasy"
)

const (
	DefaultMaxParallel = 5
	DefaultMaxRetries  = 1
)

var (
	ErrNothingToAnswer = errors.New("loop: last message must be a user or tool message")
	ErrDuplicateTool   = errors.New("loop: duplicate tool name")
)

type Agent struct {
	Model  fantasy.LanguageModel
	System string
	Tools  []fantasy.AgentTool
	// Call 是每次模型调用的模板（MaxOutputTokens、采样、ToolChoice、Headers、ProviderOptions），Prompt 与 Tools 由 loop 填。
	Call fantasy.Call

	MaxParallel int
	MaxRetries  int           // 0 用 DefaultMaxRetries，负数不重试；只重试可重试错误
	RetryDelay  time.Duration // 首次重试前的等待，0 用 fantasy 默认值；服务端给了 retry-after 以其为准

	Compaction *Compaction // nil 则不自动压缩

	// StampTime 为真时每个工具结果末尾附上完成时刻（TimeTag），session 也给用户消息附上收到的时刻。
	StampTime bool

	// Spill 存档超限的工具结果全文（见 overflow.go），返回给模型看的路径；nil 或出错即只截断。
	Spill func(ctx context.Context, text string) (string, error)
}

// Recorder 负责落库，返回 error 即中止 Run。取消后仍会被调用（ctx 不带取消），已发生的副作用必须留下。
type Recorder interface {
	Append(ctx context.Context, msgs []Msg) error
	Compacted(ctx context.Context, c Compacted) error
	ContextTokens(ctx context.Context, n int64) error
}

type Request struct {
	Messages      []fantasy.Message // 历史加本轮新消息（新消息已落库），不含 system
	ContextTokens int64             // 上一轮结束时的上下文大小，0 为未知
	// Inbox 在每步调用模型前取排队消息，并入会话并经 Recorder 落库。
	Inbox  func() []Msg
	Record Recorder
	Emit   func(Event)         // 实时增量，可能被工具协程并发调用
	Tools  []fantasy.AgentTool // 只在本轮追加的工具
	System string              // 只在本轮接在 Agent.System 之后
}

type StopReason string

const (
	StopCompleted StopReason = "completed"
	StopRepeated  StopReason = "repeated_tool_calls" // 陷入重复调用，见 repeat.go
	StopTurn      StopReason = "stop_turn"
	StopClient    StopReason = "client_tool" // 模型调用了 ClientTool，等调用方交回结果
)

type Result struct {
	Messages      []fantasy.Message // 结束时的完整会话，压缩过则以摘要开头
	Steps         int
	Usage         fantasy.Usage
	ContextTokens int64
	StopReason    StopReason
}

func (a *Agent) Run(ctx context.Context, req Request) (*Result, error) {
	tools := a.Tools
	if len(req.Tools) > 0 {
		tools = append(slices.Clip(tools), req.Tools...)
	}
	ts, err := newToolSet(tools)
	if err != nil {
		return nil, err
	}
	r := &run{a: a, req: req, ts: ts, wire: wireTools(tools), res: &Result{Messages: Repair(req.Messages), ContextTokens: req.ContextTokens}}
	if r.req.Emit == nil {
		r.req.Emit = func(Event) {}
	}
	return r.res, r.loop(ctx)
}

type run struct {
	a       *Agent
	req     Request
	ts      toolSet
	wire    []fantasy.Tool
	res     *Result
	toolRow string // 当前步 tool 行的 id
}

func (r *run) commit(ctx context.Context, msgs ...Msg) error {
	if len(msgs) == 0 {
		return nil
	}
	for _, m := range msgs {
		r.res.Messages = append(r.res.Messages, m.Message)
	}
	if r.req.Record == nil {
		return nil
	}
	return r.req.Record.Append(context.WithoutCancel(ctx), msgs)
}

func (r *run) overLimit() bool {
	c := r.a.Compaction
	return c != nil && c.ContextWindow > 0 && r.res.ContextTokens >= c.limit()
}

func (r *run) compact(ctx context.Context) error {
	done, err := r.a.Compaction.Compact(ctx, r.res.Messages)
	if err != nil || done == nil {
		return err
	}
	r.res.Usage = addUsage(r.res.Usage, done.Usage)
	if r.req.Record != nil {
		if err := r.req.Record.Compacted(context.WithoutCancel(ctx), *done); err != nil {
			return err
		}
	}
	r.res.Messages = done.Messages()
	r.res.ContextTokens = done.Tokens
	return nil
}

func (r *run) loop(ctx context.Context) error {
	if n := len(r.res.Messages); n == 0 || !answerable(r.res.Messages[n-1]) {
		return ErrNothingToAnswer
	}
	compacted := false
	var rep repeatDetector
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.req.Inbox != nil {
			if err := r.commit(ctx, r.req.Inbox()...); err != nil {
				return err
			}
		}
		// 在并入排队消息之后判断，新消息一起进摘要。
		if r.overLimit() {
			if err := r.compact(ctx); err != nil {
				return err
			}
			compacted = true
		}
		r.req.Emit(Event{Type: EventStepStart})
		// 这一步 assistant 行与 tool 行的 id，流式事件与落库共用。
		aid := NewID()
		r.toolRow = NewID()

		sr, err := r.stream(ctx, aid)
		if err != nil {
			return err
		}
		r.res.Steps++
		r.res.Usage = addUsage(r.res.Usage, sr.usage)
		// 压缩后 prompt 仍超限：本步照常落库，调用不执行，结束 Run，免得每步都压缩。
		ineffective := false
		if n := contextTokens(sr.usage); n > 0 {
			ineffective = compacted && n-sr.usage.OutputTokens >= r.a.Compaction.limit()
			r.res.ContextTokens = n
			if r.req.Record != nil {
				if err := r.req.Record.ContextTokens(context.WithoutCancel(ctx), n); err != nil {
					return err
				}
			}
		}
		compacted = false

		dispatch, notRun := sr.finalize(r.ts, ineffective)
		if sr.stale() {
			r.req.Emit(Event{Type: EventStale})
		}
		// assistant（含调用）先落库，崩溃时库里至少有调用记录，读回时由 Repair 补中断结果。
		if m, ok := assistantMessage(sr.content); ok {
			if err := r.commit(ctx, Msg{ID: aid, Message: m}); err != nil {
				return err
			}
		}
		// 取消了就不分：客户端工具与服务端的一样补取消结果。
		var client []fantasy.ToolCallContent
		if ctx.Err() == nil {
			dispatch, client = splitClient(dispatch, r.ts)
		}
		results := r.execute(ctx, dispatch)
		skip := fmt.Errorf("tool call not executed: response ended with finish reason %q", sr.finish)
		switch {
		case ctx.Err() != nil:
			skip = errCanceled
		case ineffective:
			skip = ErrCompactionIneffective
		}
		for _, c := range notRun {
			res := r.stamp(errorResult(c, skip))
			r.req.Emit(r.resultEvent(res))
			results = append(results, res)
		}
		if len(results) > 0 {
			if err := r.commit(ctx, Msg{ID: r.toolRow, Message: toolMessage(results)}); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if ineffective {
			return ErrCompactionIneffective
		}
		if len(client) > 0 {
			// 调用还悬着，不在这里压缩，免得结果交回时调用已在切点之前。
			r.res.StopReason = StopClient
			return nil
		}
		if len(dispatch) == 0 {
			r.res.StopReason = StopCompleted
			break
		}
		if slices.ContainsFunc(results, func(x fantasy.ToolResultContent) bool { return x.StopTurn }) {
			r.res.StopReason = StopTurn
			break
		}
		if rep.add(dispatch, results) {
			r.res.StopReason = StopRepeated
			break
		}
	}
	// 本轮结束时也判断，免得下一轮带着超限的上下文开始。
	if r.overLimit() {
		return r.compact(ctx)
	}
	return nil
}

// stream 请求模型并消费流；重试只包住这一段，工具执行在重试之外，避免被重复执行。
// 取消时返回已流出的部分，不报错。
func (r *run) stream(ctx context.Context, id string) (streamResult, error) {
	call := r.a.Call
	call.Prompt = append(fantasy.Prompt{}, r.res.Messages...)
	if sys := r.a.System + r.req.System; sys != "" {
		call.Prompt = append(fantasy.Prompt{fantasy.NewSystemMessage(sys)}, call.Prompt...)
	}
	call.Tools = r.wire
	if call.ToolChoice == nil && len(r.wire) > 0 {
		auto := fantasy.ToolChoiceAuto
		call.ToolChoice = &auto
	}

	opts := fantasy.DefaultRetryOptions()
	switch {
	case r.a.MaxRetries == 0:
		opts.MaxRetries = DefaultMaxRetries
	case r.a.MaxRetries < 0:
		opts.MaxRetries = 0
	default:
		opts.MaxRetries = r.a.MaxRetries
	}
	if r.a.RetryDelay > 0 {
		opts.InitialDelayIn = r.a.RetryDelay
	}
	// 网络、传输错误重试时 fantasy 给的是 nil，取本次的原始错误。
	var last error
	opts.OnRetry = func(*fantasy.ProviderError, time.Duration) {
		r.req.Emit(Event{Type: EventRetry, Text: last.Error()})
	}
	var partial streamResult
	sr, err := fantasy.RetryWithExponentialBackoffRespectingRetryHeaders[streamResult](opts)(ctx, func() (streamResult, error) {
		partial = streamResult{}
		s, err := r.a.Model.Stream(ctx, call)
		if err == nil {
			partial, err = consume(s, id, r.req.Emit)
		}
		last = err
		return partial, err
	})
	if err != nil && ctx.Err() != nil {
		return partial, nil
	}
	return sr, err
}

func splitClient(calls []fantasy.ToolCallContent, ts toolSet) (server, client []fantasy.ToolCallContent) {
	for _, c := range calls {
		if ts.client(c) {
			client = append(client, c)
		} else {
			server = append(server, c)
		}
	}
	return server, client
}

func answerable(m fantasy.Message) bool {
	return m.Role == fantasy.MessageRoleUser || m.Role == fantasy.MessageRoleTool
}

func addUsage(a, b fantasy.Usage) fantasy.Usage {
	return fantasy.Usage{
		InputTokens:         a.InputTokens + b.InputTokens,
		OutputTokens:        a.OutputTokens + b.OutputTokens,
		TotalTokens:         a.TotalTokens + b.TotalTokens,
		ReasoningTokens:     a.ReasoningTokens + b.ReasoningTokens,
		CacheCreationTokens: a.CacheCreationTokens + b.CacheCreationTokens,
		CacheReadTokens:     a.CacheReadTokens + b.CacheReadTokens,
	}
}
