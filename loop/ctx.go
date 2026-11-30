package loop

import (
	"context"

	"charm.land/fantasy"
)

type metaKey struct{}

// WithMeta 把触发本轮的消息元数据放进 ctx，工具（如 MCP 的 _meta）用 MetaFrom 读取。
func WithMeta(ctx context.Context, meta map[string]any) context.Context {
	return context.WithValue(ctx, metaKey{}, meta)
}

func MetaFrom(ctx context.Context) map[string]any {
	m, _ := ctx.Value(metaKey{}).(map[string]any)
	return m
}

type Progress struct {
	Message  string
	Progress float64
	Total    float64 // 0 表示未知
}

type progressKey struct{}

// ReportProgress 供工具在执行中上报进度，经 Emit 推给前端，不落库。
func ReportProgress(ctx context.Context, p Progress) {
	if f, ok := ctx.Value(progressKey{}).(func(Progress)); ok {
		f(p)
	}
}

func WithProgressReporter(ctx context.Context, f func(Progress)) context.Context {
	return context.WithValue(ctx, progressKey{}, f)
}

func withProgress(ctx context.Context, call fantasy.ToolCall, resultID string, emit func(Event)) context.Context {
	return WithProgressReporter(ctx, func(p Progress) {
		emit(Event{Type: EventToolProgress, MessageID: resultID, ToolCallID: call.ID, ToolName: call.Name, Text: p.Message, Progress: p.Progress, Total: p.Total})
	})
}
