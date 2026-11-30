// Package session 在进程内按会话串行驱动 loop：队列、事件广播、去重都在内存里，同一会话同一时刻只能由一个 Runner 驱动。
// 每个会话一个队列，空闲则起 Run，忙时排队；每步前从队头取 meta 相同的连续段并入当前轮，meta 不同的等本轮结束另起一轮，Compact 是屏障。
package session

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
)

const (
	dedupTTL  = 24 * time.Hour
	subBuffer = 1024
)

var (
	ErrDropped      = errors.New("session: queued command dropped") // 排队的命令因取消或停机没执行：压缩经 OnCompactEnd，要回复的经 OnRunEnd 的观察者
	ErrClosed       = errors.New("session: runner closed")
	ErrNoCompaction = errors.New("session: agent has no compaction configured")
	ErrBusy         = errors.New("session: run in progress")
	ErrOverloaded   = errors.New("session: too many runs in progress")
	errNotUser      = errors.New("session: entry must be a user or tool message")
	errBadEntry     = errors.New("session: entry must be exactly one of message, command or notify")
)

type Source string

const (
	SourceUser     Source = "user"
	SourceExternal Source = "external" // 异步工具结果等；软取消不清
)

// Command 是用户整条发来的文本命令，不落库、不交给模型。
type Command string

const (
	CmdNew       Command = "new"
	CmdInterrupt Command = "interrupt"
	CmdCompact   Command = "compact"
)

// ParseCommand 认去掉首尾空白后整条是 /new、/interrupt、/compact 的文本，不分大小写。
func ParseCommand(text string) Command {
	s, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(text)), "/")
	if !ok {
		return ""
	}
	switch c := Command(s); c {
	case CmdNew, CmdInterrupt, CmdCompact:
		return c
	}
	return ""
}

// Entry 是队列里的一条：消息（Message）、命令（Command）、通知（Notify）三者恰有其一，Send 时校验。
type Entry struct {
	Source Source
	// Command 是命令：排队作为屏障；CmdInterrupt 例外，立即软取消并排到队头。
	Command Command
	// Reply 只用于命令：执行完回一条 assistant 文本（不落库，流式发出并进 RunEnd.Texts）。
	Reply bool
	// Notify 是通知：排队作为屏障，轮到时作为一条 assistant 文本落库、不调模型；取消与停机都不丢。
	Notify string
	// Done 只用于通知：落库后以 nil 调用，落不进去以错误调用。
	Done    func(error)
	Meta    map[string]any
	Message fantasy.Message
	// Sender 是实际发送方，原样落库，取值由调用方定义。
	Sender string
	// ID 是消息 id（落库为 Msg.ID）；调用方给了就兼作去重键，24h 内同一会话重复投递只留一条，空则生成。
	ID string
	// RunID 非空且这条起了新 Run 时用作 Run 的 id（AG-UI 请求里的 runId）。
	RunID string
	// Tools 是调用方自己执行的工具（loop.ClientTool），这条起了新 Run 时挂在本轮；与服务端工具重名的跳过。
	Tools []fantasy.AgentTool
	// Limited 为真时要新起 Run 而在跑的会话数已达 MaxRuns，整批不投，报 ErrOverloaded；看批里的第一条。
	Limited bool
}

const (
	EventRunStart    loop.EventType = "run_start"
	EventUserMessage loop.EventType = "user_message" // 落库的用户消息（含外部投回的），MessageID 即 Msg.ID
	EventCompacted   loop.EventType = "compacted"
	EventRunEnd      loop.EventType = "run_end"
)

// Event 是会话事件：loop 的实时增量，加上 Run 起止、落库的用户消息与压缩。手动压缩也包在一对 run_start / run_end 里。
type Event struct {
	Run string `json:"run,omitempty"`
	loop.Event
	Message  *fantasy.Message `json:"message,omitempty"`
	Error    string           `json:"error,omitempty"`
	Canceled bool             `json:"canceled,omitempty"`
	Usage    *fantasy.Usage   `json:"usage,omitempty"`
	Provider string           `json:"provider,omitempty"` // Usage 出自的模型
	Model    string           `json:"model,omitempty"`
	// Gap 表示这个订阅方在此之前丢过事件（消费慢），已流出的内容不可信，应以快照为准。
	Gap bool `json:"gap,omitempty"`
}

func (e *Event) withUsage(m fantasy.LanguageModel, u fantasy.Usage) {
	e.Usage = &u
	if m != nil {
		e.Provider, e.Model = m.Provider(), m.Model()
	}
}

type RunEnd struct {
	RunID    string
	Texts    []string // 本次 Run 落库的 assistant 文本，按序
	LastID   string   // 最后一条落库的 assistant 消息的 id
	Result   *loop.Result
	Err      error
	Canceled bool
}

type Runner struct {
	agent atomic.Pointer[loop.Agent]
	Store Store
	Log   *slog.Logger
	// Prepare 给每轮的 ctx 注入会话相关的值（调用方身份、异步工具的投递口等）。
	Prepare func(ctx context.Context, sessionID string) context.Context
	// Extend 给本轮追加系统提示与工具（ctx 已带 meta 与 Prepare 的值）。
	Extend       func(ctx context.Context, sessionID string) (system string, tools []fantasy.AgentTool)
	OnCompactEnd func(sessionID string, err error)
	// MaxRuns 是同时在跑的会话数上限，只拦 Limited 的投递；nil 不限。
	MaxRuns func() int

	ends []func(sessionID string, e RunEnd)

	life context.Context
	stop context.CancelFunc

	mu        sync.Mutex
	closed    bool
	sessions  map[string]*state
	active    int
	subs      map[string]map[chan Event]*sub
	seen      map[string]time.Time
	lastSweep time.Time
	wg        sync.WaitGroup
}

type state struct {
	queue   []queued
	running bool
	cancel  context.CancelFunc
}

type queued struct {
	Entry
	key  string
	note string
}

func New(a *loop.Agent, s Store) *Runner {
	life, stop := context.WithCancel(context.Background())
	r := &Runner{
		Store: s, Log: slog.Default(),
		life: life, stop: stop,
		sessions: map[string]*state{}, subs: map[string]map[chan Event]*sub{}, seen: map[string]time.Time{},
	}
	r.agent.Store(a)
	return r
}

// OnRunEnd 登记 Run 结束的观察者（推送等出口），在投递之前登记。与 Subscribe 不同，它同步调用、不丢，
// 观察者自己判断会话归不归它管，耗时的事交给自己的协程。
func (r *Runner) OnRunEnd(f func(sessionID string, e RunEnd)) { r.ends = append(r.ends, f) }

func (r *Runner) runEnd(id string, e RunEnd) {
	for _, f := range r.ends {
		f(id, e)
	}
}

// Agent 是当前版本的 agent。
func (r *Runner) Agent() *loop.Agent { return r.agent.Load() }

// SetAgent 换成新版本的 agent，之后开始的 Run 和压缩才用它，进行中的不受影响。
func (r *Runner) SetAgent(a *loop.Agent) { r.agent.Store(a) }

// Send 把一批条目按序放进会话队列，空闲则起 Run，返回实际投递的条数（去掉 ID 重复的）。
func (r *Runner) Send(sessionID string, e ...Entry) (int, error) {
	return r.send(sessionID, false, e)
}

// Start 同 Send，但会话忙（有 Run 在跑或队列非空）时整批不投，报 ErrBusy。
func (r *Runner) Start(sessionID string, e ...Entry) (int, error) {
	return r.send(sessionID, true, e)
}

func (r *Runner) send(sessionID string, idle bool, entries []Entry) (int, error) {
	for _, e := range entries {
		if err := e.check(); err != nil {
			return 0, err
		}
	}
	var after []func()
	defer func() {
		for _, f := range after {
			f()
		}
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, ErrClosed
	}
	st := r.sessions[sessionID]
	if idle && st != nil && st.running {
		return 0, ErrBusy
	}
	if (st == nil || !st.running) && len(entries) > 0 && entries[0].Limited && r.MaxRuns != nil && r.active >= r.MaxRuns() {
		return 0, ErrOverloaded
	}
	if st == nil {
		st = &state{}
		r.sessions[sessionID] = st
	}
	n := 0
	stamp := r.agent.Load().StampTime
	for _, e := range entries {
		if e.Source == "" {
			e.Source = SourceUser
		}
		if e.ID == "" {
			e.ID = loop.NewID()
		} else if r.dedup(dedupKey(sessionID, e.ID)) {
			continue
		}
		n++
		if e.Command == CmdInterrupt {
			note := "当前没有正在运行的任务。"
			if st.running {
				note = "已打断。"
			}
			after = append(after, r.drop(sessionID, st, false)...)
			st.queue = append([]queued{{Entry: e, note: note}}, st.queue...)
			continue
		}
		switch {
		case !stamp || e.barrier():
		case e.Message.Role == fantasy.MessageRoleTool:
			e.Message = loop.StampTool(e.Message, loop.Now())
		default:
			e.Message = loop.StampUser(e.Message, loop.Now())
		}
		st.queue = append(st.queue, queued{Entry: e, key: metaKey(e.Meta)})
	}
	if len(st.queue) == 0 {
		if !st.running {
			delete(r.sessions, sessionID)
		}
		return 0, nil
	}
	if !st.running {
		st.running = true
		r.active++
		r.wg.Add(1)
		go r.drive(sessionID, st)
	}
	return n, nil
}

func (e Entry) barrier() bool { return e.Command != "" || e.Notify != "" }

func (e Entry) check() error {
	kinds := 0
	for _, set := range []bool{e.Message.Role != "", e.Command != "", e.Notify != ""} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds != 1, e.Reply && e.Command == "", e.Done != nil && e.Notify == "":
		return errBadEntry
	case e.Message.Role != "" && e.Message.Role != fantasy.MessageRoleUser && e.Message.Role != fantasy.MessageRoleTool:
		return errNotUser
	}
	return nil
}

func dedupKey(sessionID, id string) string { return sessionID + "\x00" + id }

// Seen 返回 ids 里已经投递过的（还在队列里、在跑或已处理，去重期内）。
func (r *Runner) Seen(sessionID string, ids []string) map[string]bool {
	out := map[string]bool{}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, id := range ids {
		if t, ok := r.seen[dedupKey(sessionID, id)]; ok && now.Sub(t) < dedupTTL {
			out[id] = true
		}
	}
	return out
}

// Delivered 返回 ids 里已投递过的：已落库的，加上还在内存里没落库的（Seen）。
func (r *Runner) Delivered(ctx context.Context, sessionID string, ids []string) (map[string]bool, error) {
	has, err := r.Store.Has(ctx, sessionID, ids)
	if err != nil {
		return nil, err
	}
	maps.Copy(has, r.Seen(sessionID, ids))
	return has, nil
}

// ToolCalls 见 loop.ToolCalls，看的是库里的历史。
func (r *Runner) ToolCalls(ctx context.Context, sessionID string) (pending, answered map[string]bool, err error) {
	msgs, _, err := r.Store.Load(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	pending, answered = loop.ToolCalls(msgs)
	return pending, answered, nil
}

func (r *Runner) dedup(k string) bool {
	now := time.Now()
	if t, ok := r.seen[k]; ok && now.Sub(t) < dedupTTL {
		return true
	}
	r.seen[k] = now
	if now.Sub(r.lastSweep) > time.Hour {
		for k, t := range r.seen {
			if now.Sub(t) >= dedupTTL {
				delete(r.seen, k)
			}
		}
		r.lastSweep = now
	}
	return false
}

func metaKey(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "!" + err.Error()
	}
	return string(b)
}

// take 从队头取 meta 为 key 的连续消息段；只取连续段，保证顺序且排在前面的其他 meta 不被插队。调用方持锁。
func take(st *state, key string) []queued {
	n := 0
	for n < len(st.queue) && !st.queue[n].barrier() && st.queue[n].key == key {
		n++
	}
	batch := st.queue[:n:n]
	st.queue = st.queue[n:]
	return batch
}

func (r *Runner) drive(id string, st *state) {
	defer r.wg.Done()
	for {
		r.mu.Lock()
		if len(st.queue) == 0 || r.closed {
			st.running = false
			r.active--
			if len(st.queue) == 0 {
				delete(r.sessions, id)
			}
			r.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(r.life)
		st.cancel = cancel
		head := st.queue[0]
		var batch []queued
		if head.barrier() {
			st.queue = st.queue[1:]
		} else {
			batch = take(st, head.key)
		}
		r.mu.Unlock()

		switch {
		case head.Notify != "":
			r.notify(id, head.Entry)
		case head.Command != "":
			r.command(ctx, id, head)
		default:
			r.run(ctx, id, st, batch)
		}
		r.mu.Lock()
		st.cancel = nil
		r.mu.Unlock()
		cancel()
	}
}

func (r *Runner) emitter(id, runID string) func(Event) {
	return func(ev Event) {
		ev.Run = runID
		r.publish(id, ev)
	}
}

func (r *Runner) run(ctx context.Context, id string, st *state, batch []queued) {
	runID := cmp.Or(batch[0].RunID, loop.NewID())
	emit := r.emitter(id, runID)
	emit(Event{Event: loop.Event{Type: EventRunStart}})
	rec := &recorder{r: r, id: id, emit: emit}

	a := r.agent.Load()
	res, appended, err := r.start(ctx, a, id, st, batch, rec)
	if !appended {
		r.persist(id, batch, rec)
	}
	canceled := ctx.Err() != nil
	// Run 本身失败（工具错误不算、取消不算）不自动重启，队列照常往下走；这一批已落库，下一轮和新消息一起交给模型。
	if err != nil && !canceled {
		r.Log.Error("session: run failed", "session", id, "run", runID, "err", err)
	}
	end := Event{Event: loop.Event{Type: EventRunEnd}, Canceled: canceled}
	if err != nil && !canceled {
		end.Error = err.Error()
	}
	if res != nil {
		end.withUsage(a.Model, res.Usage)
	}
	emit(end)
	rec.mu.Lock()
	e := RunEnd{RunID: runID, Texts: rec.texts, LastID: rec.lastID, Result: res, Err: err, Canceled: canceled}
	rec.mu.Unlock()
	r.runEnd(id, e)
}

// start 读历史、落这一批、跑 loop，appended 报告这一批是否已落库。
// 读历史与落库不受取消影响：用户消息先落库，取消交给 loop 在第一步前返回。
func (r *Runner) start(ctx context.Context, a *loop.Agent, id string, st *state, batch []queued, rec *recorder) (*loop.Result, bool, error) {
	history, tokens, err := r.Store.Load(context.WithoutCancel(ctx), id)
	if err != nil {
		return nil, false, err
	}
	// 由通知开头的会话第一条是 assistant，有的 provider 要求首条是 user，补一条占位（不落库）。
	if len(history) > 0 && history[0].Role == fantasy.MessageRoleAssistant {
		history = append([]fantasy.Message{fantasy.NewUserMessage("（会话由系统通知开始）")}, history...)
	}
	msgs := messages(batch)
	if err := rec.Append(context.WithoutCancel(ctx), msgs); err != nil {
		return nil, false, err
	}
	rctx := loop.WithMeta(ctx, batch[0].Meta)
	if r.Prepare != nil {
		rctx = r.Prepare(rctx, id)
	}
	key := batch[0].key
	var sys string
	var extra []fantasy.AgentTool
	if r.Extend != nil {
		sys, extra = r.Extend(rctx, id)
	}
	extra = r.withClient(id, a, extra, batch[0].Tools)
	res, err := a.Run(rctx, loop.Request{
		Messages:      append(history, plain(msgs)...),
		ContextTokens: tokens,
		Inbox:         func() []loop.Msg { return r.inbox(st, key) },
		Record:        rec,
		Emit:          func(e loop.Event) { rec.emit(Event{Event: e}) },
		Tools:         extra,
		System:        sys,
	})
	return res, true, err
}

func (r *Runner) withClient(id string, a *loop.Agent, extra, client []fantasy.AgentTool) []fantasy.AgentTool {
	if len(client) == 0 {
		return extra
	}
	names := map[string]bool{}
	for _, t := range slices.Concat(a.Tools, extra) {
		names[t.Info().Name] = true
	}
	for _, t := range client {
		if n := t.Info().Name; names[n] {
			r.Log.Warn("session: client tool shadowed by a server tool", "session", id, "tool", n)
			continue
		}
		extra = append(extra, t)
	}
	return extra
}

func (r *Runner) inbox(st *state, key string) []loop.Msg {
	r.mu.Lock()
	defer r.mu.Unlock()
	return messages(take(st, key))
}

func messages(q []queued) []loop.Msg {
	out := make([]loop.Msg, len(q))
	for i, e := range q {
		out[i] = loop.Msg{ID: e.ID, Sender: e.Sender, Message: e.Message}
	}
	return out
}

func plain(msgs []loop.Msg) []fantasy.Message {
	out := make([]fantasy.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.Message
	}
	return out
}

// persist 落库没交给 loop 的消息；落不进去就忘掉它们的去重键，让同一 id 能重发。
func (r *Runner) persist(id string, q []queued, rec *recorder) {
	if len(q) == 0 {
		return
	}
	if err := rec.Append(context.Background(), messages(q)); err != nil {
		r.Log.Error("session: keep queued messages", "session", id, "count", len(q), "err", err)
		r.mu.Lock()
		for _, e := range q {
			delete(r.seen, dedupKey(id, e.ID))
		}
		r.mu.Unlock()
	}
}

// flush 在停机时按序处理剩下的条目：消息落库，/new 照写切点，其余命令不执行，以 ErrDropped 回调。
func (r *Runner) flush(id string, st *state) {
	r.mu.Lock()
	q := st.queue
	st.queue = nil
	r.mu.Unlock()
	rec := &recorder{r: r, id: id, emit: func(ev Event) { r.publish(id, ev) }}
	var msgs []queued
	for _, e := range q {
		if !e.barrier() {
			msgs = append(msgs, e)
			continue
		}
		r.persist(id, msgs, rec)
		msgs = nil
		if e.Notify != "" {
			r.notify(id, e.Entry)
			continue
		}
		var text string
		err := ErrDropped
		switch e.Command {
		case CmdNew:
			if text, err = r.newSession(context.Background(), id); err != nil {
				r.Log.Error("session: command failed", "session", id, "command", e.Command, "err", err)
			}
		case CmdCompact:
			r.compactEnd(id, ErrDropped)
		}
		if e.Reply {
			end := RunEnd{RunID: cmp.Or(e.RunID, loop.NewID()), Err: err}
			if err == nil {
				end.Texts = []string{text}
			}
			r.runEnd(id, end)
		}
	}
	r.persist(id, msgs, rec)
}

// notify 把通知作为一条 assistant 文本落库并流出，不调模型；与普通回复一样交给 OnRunEnd 的观察者。
func (r *Runner) notify(id string, e Entry) {
	runID := cmp.Or(e.RunID, loop.NewID())
	emit := r.emitter(id, runID)
	emit(Event{Event: loop.Event{Type: EventRunStart}})
	rec := &recorder{r: r, id: id, emit: emit}
	msg := fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: e.Notify}}}
	err := rec.Append(context.Background(), []loop.Msg{{ID: e.ID, Message: msg}})
	end := Event{Event: loop.Event{Type: EventRunEnd}}
	if err != nil {
		r.Log.Error("session: notify", "session", id, "entry", e.ID, "err", err)
		r.mu.Lock()
		delete(r.seen, dedupKey(id, e.ID))
		r.mu.Unlock()
		end.Error = err.Error()
	} else {
		emit(Event{Event: loop.Event{Type: loop.EventTextStart, MessageID: e.ID}})
		emit(Event{Event: loop.Event{Type: loop.EventTextDelta, MessageID: e.ID, Delta: e.Notify}})
		emit(Event{Event: loop.Event{Type: loop.EventTextEnd, MessageID: e.ID}})
	}
	emit(end)
	if e.Done != nil {
		e.Done(err)
	}
	if err == nil {
		rec.mu.Lock()
		end := RunEnd{RunID: runID, Texts: rec.texts, LastID: rec.lastID}
		rec.mu.Unlock()
		r.runEnd(id, end)
	}
}

// newSession 写空摘要作切点：之后的上下文从这里开始，原始消息照留。
func (r *Runner) newSession(ctx context.Context, id string) (string, error) {
	if err := r.Store.Compact(ctx, id, fantasy.Message{Role: fantasy.MessageRoleUser}, 0); err != nil {
		return "", err
	}
	return "已开始新会话，之前的对话不再作为上下文。", nil
}

func (r *Runner) command(ctx context.Context, id string, e queued) {
	runID := cmp.Or(e.RunID, loop.NewID())
	emit := r.emitter(id, runID)
	emit(Event{Event: loop.Event{Type: EventRunStart}})
	a := r.agent.Load()
	var text string
	var err error
	var usage *fantasy.Usage
	switch e.Command {
	case CmdCompact:
		text, usage, err = r.compact(ctx, a, id, emit)
	case CmdNew:
		text, err = r.newSession(context.WithoutCancel(ctx), id)
	case CmdInterrupt:
		text = e.note
	}
	canceled := ctx.Err() != nil
	if err != nil && !canceled {
		r.Log.Error("session: command failed", "session", id, "command", e.Command, "err", err)
	}
	end := Event{Event: loop.Event{Type: EventRunEnd}, Canceled: canceled}
	if usage != nil {
		end.withUsage(a.Model, *usage)
	}
	var texts []string
	switch {
	case canceled:
	case e.Reply:
		if err != nil {
			text = commandFailed(err)
		}
		mid := loop.NewID()
		emit(Event{Event: loop.Event{Type: loop.EventTextStart, MessageID: mid}})
		emit(Event{Event: loop.Event{Type: loop.EventTextDelta, MessageID: mid, Delta: text}})
		emit(Event{Event: loop.Event{Type: loop.EventTextEnd, MessageID: mid}})
		texts = []string{text}
	case err != nil:
		end.Error = err.Error()
	}
	emit(end)
	if e.Command == CmdCompact {
		r.compactEnd(id, err)
	}
	if e.Reply {
		r.runEnd(id, RunEnd{RunID: runID, Texts: texts, Err: err, Canceled: canceled})
	}
}

func commandFailed(err error) string {
	if errors.Is(err, ErrNoCompaction) {
		return "该助手没有配置上下文压缩。"
	}
	return "命令执行失败：" + err.Error()
}

func (r *Runner) compact(ctx context.Context, a *loop.Agent, id string, emit func(Event)) (string, *fantasy.Usage, error) {
	c := a.Compaction
	if c == nil {
		return "", nil, ErrNoCompaction
	}
	msgs, before, err := r.Store.Load(ctx, id)
	if err != nil {
		return "", nil, err
	}
	done, err := c.Compact(ctx, loop.Repair(msgs))
	if err != nil {
		return "", nil, err
	}
	if done == nil {
		return "上下文太短，无需压缩。", nil, nil
	}
	rec := &recorder{r: r, id: id, emit: emit}
	if err := rec.Compacted(context.WithoutCancel(ctx), *done); err != nil {
		return "", &done.Usage, err
	}
	if before > 0 {
		return fmt.Sprintf("已压缩，上下文从约 %d 降到约 %d tokens。", before, done.Tokens), &done.Usage, nil
	}
	return "已压缩。", &done.Usage, nil
}

func (r *Runner) compactEnd(id string, err error) {
	if r.OnCompactEnd != nil {
		r.OnCompactEnd(id, err)
	}
}

// Cancel 中止当前 Run：hard 清空队列（通知除外），否则只清 source=user 的条目，外部结果保留、之后另起一轮。
func (r *Runner) Cancel(id string, hard bool) {
	r.mu.Lock()
	st := r.sessions[id]
	var after []func()
	if st != nil {
		after = r.drop(id, st, hard)
	}
	r.mu.Unlock()
	for _, f := range after {
		f()
	}
}

// drop 按 Cancel 的规则清队列，返回要在放锁后执行的回调与取消。调用方持锁。
func (r *Runner) drop(id string, st *state, hard bool) []func() {
	var keep []queued
	var after []func()
	for _, e := range st.queue {
		switch {
		case e.Notify != "", !hard && e.Source == SourceExternal:
			keep = append(keep, e)
		case e.Command == CmdCompact:
			after = append(after, func() { r.compactEnd(id, ErrDropped) })
		}
	}
	st.queue = keep
	if st.cancel != nil {
		after = append(after, st.cancel)
	}
	return after
}

func (r *Runner) Busy(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.sessions[id]
	return st != nil && st.running
}

// Subscribe 订阅会话事件，只收到之后的增量；消费慢了丢事件（不能让慢连接卡住 Run），之后送达的第一个事件带 Gap。
func (r *Runner) Subscribe(id string) (<-chan Event, func()) {
	ch := make(chan Event, subBuffer)
	r.mu.Lock()
	if r.subs[id] == nil {
		r.subs[id] = map[chan Event]*sub{}
	}
	r.subs[id][ch] = &sub{}
	r.mu.Unlock()
	return ch, sync.OnceFunc(func() {
		r.mu.Lock()
		delete(r.subs[id], ch)
		if len(r.subs[id]) == 0 {
			delete(r.subs, id)
		}
		r.mu.Unlock()
	})
}

type sub struct{ lost bool }

func (r *Runner) publish(id string, ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch, s := range r.subs[id] {
		e := ev
		e.Gap = s.lost
		select {
		case ch <- e:
			s.lost = false
		default:
			s.lost = true
		}
	}
}

// Close 停止接收新消息，等正在跑的 Run 结束；ctx 到期则取消它们。之后按序处理剩下的条目（见 flush）。
func (r *Runner) Close(ctx context.Context) {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		r.stop()
		<-done
	}
	r.stop()
	r.mu.Lock()
	left := make(map[string]*state, len(r.sessions))
	for id, st := range r.sessions {
		left[id] = st
	}
	r.mu.Unlock()
	for id, st := range left {
		r.flush(id, st)
	}
}

type recorder struct {
	r    *Runner
	id   string
	emit func(Event)

	mu     sync.Mutex
	texts  []string
	lastID string
}

func (c *recorder) Append(ctx context.Context, msgs []loop.Msg) error {
	if err := c.r.Store.Append(ctx, c.id, msgs); err != nil {
		return err
	}
	c.mu.Lock()
	for _, m := range msgs {
		if m.Role == fantasy.MessageRoleAssistant {
			c.lastID = m.ID
			if t := loop.TextOf(m.Message); t != "" {
				c.texts = append(c.texts, t)
			}
		}
	}
	c.mu.Unlock()
	// assistant 与 tool 已经流式发过，只补发用户消息。
	for i := range msgs {
		if msgs[i].Role == fantasy.MessageRoleUser {
			c.emit(Event{Event: loop.Event{Type: EventUserMessage, MessageID: msgs[i].ID}, Message: &msgs[i].Message})
		}
	}
	return nil
}

func (c *recorder) Compacted(ctx context.Context, done loop.Compacted) error {
	if err := c.r.Store.Compact(ctx, c.id, done.Summary, done.Tokens); err != nil {
		return err
	}
	c.emit(Event{Event: loop.Event{Type: EventCompacted}, Message: &done.Summary})
	return nil
}

func (c *recorder) ContextTokens(ctx context.Context, n int64) error {
	return c.r.Store.SetContextTokens(ctx, c.id, n)
}
