package loop

import (
	"charm.land/fantasy"
)

// Repair 让每条带客户端工具调用的 assistant 后面紧跟一条按调用顺序排列的 tool 消息：
// 缺结果的（执行中崩溃）补中断错误，配不上调用的结果丢弃。只在读时修，不写库。
func Repair(msgs []fantasy.Message) []fantasy.Message {
	out := make([]fantasy.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == fantasy.MessageRoleTool {
			continue
		}
		out = append(out, m)
		if m.Role != fantasy.MessageRoleAssistant {
			continue
		}
		got := map[string]fantasy.ToolResultPart{}
		for ; i+1 < len(msgs) && msgs[i+1].Role == fantasy.MessageRoleTool; i++ {
			for _, p := range msgs[i+1].Content {
				if r, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
					got[r.ToolCallID] = r
				}
			}
		}
		var parts []fantasy.MessagePart
		for _, p := range m.Content {
			c, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](p)
			if !ok || c.ProviderExecuted {
				continue
			}
			r, ok := got[c.ToolCallID]
			if !ok {
				r = fantasy.ToolResultPart{ToolCallID: c.ToolCallID, Output: fantasy.ToolResultOutputContentError{Error: errInterrupted}}
			}
			parts = append(parts, r)
		}
		if len(parts) > 0 {
			out = append(out, fantasy.Message{Role: fantasy.MessageRoleTool, Content: parts})
		}
	}
	return out
}
