package agui

import (
	"cmp"
	"context"
	"iter"
	"time"

	"github.com/ymic-ai/agentloop/loop"
	"github.com/ymic-ai/agentloop/session"
)

// DefaultKeepAlive 是 Follower.Run 没有事件时给出心跳的间隔。
const DefaultKeepAlive = 15 * time.Second

// Follower 订阅一个会话并翻译成 AG-UI 事件。必须在投递消息之前建立，否则会漏掉 Run 的开头。
//   - 一个请求一个 Run（SSE）：投递后用 Run 跟到结束；
//   - 长连接跨 Run 持续推（WebSocket）：自己从 C 读，交给 Translate。
type Follower struct {
	*Translator
	// C 是原始的会话事件，消费慢时丢事件（见 session.Runner.Subscribe）。
	C         <-chan session.Event
	KeepAlive time.Duration // 0 即 DefaultKeepAlive

	runner *session.Runner
	unsub  func()
}

func (c Codec) Follow(r *session.Runner, threadID string) *Follower {
	ch, unsub := r.Subscribe(threadID)
	return &Follower{Translator: c.NewTranslator(threadID), C: ch, runner: r, unsub: unsub}
}

// Close 退订，可重复调用。
func (f *Follower) Close() { f.unsub() }

// Run 逐个给出 runID 这个 Run 的 AG-UI 事件，到 RUN_FINISHED / RUN_ERROR 为止，别的 Run 的事件跳过；ctx 结束即停。
// KeepAlive 内没有事件时给出 nil，调用方借此发心跳。Run 的结束事件因消费慢被丢时，以会话空闲为准补发结束。
func (f *Follower) Run(ctx context.Context, runID string) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		tick := time.NewTicker(cmp.Or(f.KeepAlive, DefaultKeepAlive))
		defer tick.Stop()
		started := false
		emit := func(evs []Event) bool {
			for _, e := range evs {
				if !yield(e) {
					return false
				}
			}
			started = started || len(evs) > 0
			return !started || f.InRun()
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// Runner 先发完 run_end 再置空闲，空闲且缓冲已空即事件都到了（或丢了）。
				if started && !f.runner.Busy(f.ThreadID) && len(f.C) == 0 {
					emit(f.Translate(session.Event{Run: runID, Event: loop.Event{Type: session.EventRunEnd}}))
					return
				}
				if !yield(nil) {
					return
				}
			case e := <-f.C:
				if e.Run == runID && !emit(f.Translate(e)) {
					return
				}
			}
		}
	}
}
