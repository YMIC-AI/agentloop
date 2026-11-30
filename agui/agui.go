// Package agui 把 session 接到 AG-UI 协议上：
//   - 输入：RunAgentInput 里的用户消息、工具结果、客户端工具 → fantasy（input.go）；
//   - 历史：落库的消息 → AG-UI 消息（history.go）；
//   - 流式：会话事件 → AG-UI 事件（Translator），跟一次 Run 到结束（Follower），SSE 编码（SSE）。
//
// 转换规则由 Codec 定制，零值可用。
package agui

import "cmp"

const (
	DefaultNamespace    = "agentloop"
	DefaultMaxMedia     = 500 << 20
	DefaultMaxToolImage = 10 << 20
)

// Codec 是 AG-UI 与 fantasy 消息之间的转换规则。
type Codec struct {
	// Namespace 是 CUSTOM 事件名与工具结果 metadata 键的前缀，空用 DefaultNamespace。
	Namespace string
	// ExpandText 识别调用方自己往用户消息里加的文本（如附件说明）：ok 为真时，历史里换成 parts，事件里不发。
	ExpandText func(text string) (parts []Part, ok bool)
	// AcceptURL 判断用户消息里 url 源的媒体能否接收，nil 即只收 data 源。
	AcceptURL func(url string) bool
	// MaxMedia 是用户消息里单个 data 源媒体的上限，MaxToolImage 是调用方交回的工具结果图片的上限；0 用默认值。
	MaxMedia     int
	MaxToolImage int
}

func (c Codec) namespace() string { return cmp.Or(c.Namespace, DefaultNamespace) }

func (c Codec) expand(text string) ([]Part, bool) {
	if c.ExpandText == nil {
		return nil, false
	}
	return c.ExpandText(text)
}
