package session

import (
	"context"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
)

// Store 是会话的持久化，与存储介质无关；同一会话的调用由 Runner 串行发出。
// 会话的生效历史 = 最近一次 Compact 写下的摘要（空消息则没有）+ 其后 Append 的消息。
type Store interface {
	// Load 返回生效历史（原样，loop 负责 Repair）与最近一次记下的上下文大小；没有的会话返回空。
	Load(ctx context.Context, sessionID string) (msgs []fantasy.Message, contextTokens int64, err error)
	// Append 按序追加消息，msgs 的 ID 在会话内唯一。
	Append(ctx context.Context, sessionID string, msgs []loop.Msg) error
	// Compact 以 summary 为新起点（Content 为空即只切断，不留摘要），上下文大小置为 tokens；原始消息删不删由实现决定。
	Compact(ctx context.Context, sessionID string, summary fantasy.Message, tokens int64) error
	SetContextTokens(ctx context.Context, sessionID string, n int64) error
	// Has 返回 ids 里已经 Append 过的，用于去重。
	Has(ctx context.Context, sessionID string, ids []string) (map[string]bool, error)
}

// History 是可选接口，给前端看历史：Store 同时实现它，agui.Codec.History 就能直接分页给出 AG-UI 消息。
// 给的是 Append 过的原始消息（不含摘要，不受 Compact 影响，除非实现在 Compact 时删了它们）。
type History interface {
	// History 返回游标 before 之前（空即从最新）最多 limit 条消息，按时间正序，ID 与 Append 时一致；
	// next 是更早一页的游标，空即到头。游标的格式由实现定。
	History(ctx context.Context, sessionID, before string, limit int) (msgs []loop.Msg, next string, err error)
}
