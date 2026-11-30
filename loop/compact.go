package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"charm.land/fantasy"
)

var ErrCompactionIneffective = errors.New("loop: context still exceeds the limit after compaction")

const (
	DefaultThreshold = 0.8

	SummaryPrefix    = "以下是此前对话的摘要（原始消息已压缩），请在此基础上继续：\n\n"
	LatestUserPrefix = "\n\n---\n以下是用户最新的消息原文（摘要中已包含，尚未回复）：\n\n"
)

// SummarizeFunc 返回摘要文本与这次调用的 usage。
type SummarizeFunc func(ctx context.Context, msgs []fantasy.Message) (string, fantasy.Usage, error)

// Compaction：上下文大小只看模型返回的 usage，不估算。
type Compaction struct {
	ContextWindow int64
	Threshold     float64 // 已用达到窗口的此比例即压缩，0 用 DefaultThreshold
	Summarize     SummarizeFunc
}

// Compacted 是压缩后的会话：只有一条摘要（末尾未回复的用户消息原文并在其中）。
type Compacted struct {
	Summary fantasy.Message
	Tokens  int64 // 摘要的 output tokens（不含思考），作为压缩后上下文大小的起点
	Usage   fantasy.Usage
}

func (c Compacted) Messages() []fantasy.Message { return []fantasy.Message{c.Summary} }

func contextTokens(u fantasy.Usage) int64 {
	in := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
	if in == 0 {
		return 0
	}
	return in + u.OutputTokens
}

func (c *Compaction) limit() int64 {
	t := c.Threshold
	if t <= 0 || t >= 1 {
		t = DefaultThreshold
	}
	return int64(float64(c.ContextWindow) * t)
}

// Compact 无视阈值把全部消息压成一条摘要，手动压缩直接调它；消息不足两条时返回 nil。
// 末尾未回复的用户消息不超过窗口 1/10 字符时原文并进摘要，免得模型只看到转述。
func (c *Compaction) Compact(ctx context.Context, msgs []fantasy.Message) (*Compacted, error) {
	if c.Summarize == nil {
		return nil, errors.New("loop: compaction has no Summarize")
	}
	if len(msgs) < 2 {
		return nil, nil
	}
	text, usage, err := c.Summarize(ctx, msgs)
	if err != nil {
		return nil, fmt.Errorf("loop: summarize: %w", err)
	}
	parts := []fantasy.MessagePart{fantasy.TextPart{Text: SummaryPrefix + text}}
	i := len(msgs)
	for i > 0 && msgs[i-1].Role == fantasy.MessageRoleUser && !isSummary(msgs[i-1]) {
		i--
	}
	if users := msgs[i:]; len(users) > 0 && (c.ContextWindow <= 0 || countChars(users) <= c.ContextWindow/10) {
		parts = append(parts, fantasy.TextPart{Text: LatestUserPrefix})
		for _, m := range users {
			parts = append(parts, m.Content...)
		}
	}
	return &Compacted{Summary: fantasy.Message{Role: fantasy.MessageRoleUser, Content: parts}, Tokens: max(usage.OutputTokens-usage.ReasoningTokens, 0), Usage: usage}, nil
}

func isSummary(m fantasy.Message) bool {
	if len(m.Content) == 0 {
		return false
	}
	t, ok := fantasy.AsMessagePart[fantasy.TextPart](m.Content[0])
	return ok && strings.HasPrefix(t.Text, SummaryPrefix)
}

func countChars(msgs []fantasy.Message) int64 {
	var n int
	for _, m := range msgs {
		for _, p := range m.Content {
			if t, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
				n += utf8.RuneCountInString(t.Text)
			}
		}
	}
	return int64(n)
}

const DefaultSummaryPrompt = `你在为一段智能体对话做上下文压缩。摘要会替代全部旧消息，成为继续工作时唯一的上下文，务必完整、具体。

按以下结构输出：
## 用户目标
用户的原始请求（尽量保留原话）以及后续补充、修改的要求。
## 当前进展
已完成的事、正在做的事（做到哪一步）、剩余待办。
## 关键信息
工具调用得到的关键结论、数据、ID、路径、链接、数字（最近一次工具结果的关键数据要完整保留，原文不会再给出）；做过的决定及原因；失败过的尝试及原因。
## 下一步
具体可执行的下一步。

不要编造，不要寒暄，不限长度，宁可详细。`

// Summarizer 用独立的模型调用生成摘要；历史渲染成纯文本，避开工具定义、推理签名等跨厂商兼容问题。
func Summarizer(model fantasy.LanguageModel, opts fantasy.ProviderOptions, prompt string) SummarizeFunc {
	if prompt == "" {
		prompt = DefaultSummaryPrompt
	}
	return func(ctx context.Context, msgs []fantasy.Message) (string, fantasy.Usage, error) {
		resp, err := model.Generate(ctx, fantasy.Call{
			Prompt: fantasy.Prompt{
				fantasy.NewSystemMessage(prompt),
				fantasy.NewUserMessage("<transcript>\n" + Transcript(msgs, 4000) + "\n</transcript>\n\n请按要求输出摘要。"),
			},
			ProviderOptions: opts,
		})
		if err != nil {
			return "", fantasy.Usage{}, err
		}
		text := strings.TrimSpace(resp.Content.Text())
		if text == "" {
			return "", resp.Usage, errors.New("empty summary")
		}
		return text, resp.Usage, nil
	}
}

// Transcript 把消息渲染成纯文本，单段超过 maxRunes 时保留首尾。
func Transcript(msgs []fantasy.Message, maxRunes int) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, p := range m.Content {
			if v, ok := fantasy.AsMessagePart[fantasy.TextPart](p); ok {
				fmt.Fprintf(&b, "[%s] %s\n", m.Role, clip(v.Text, maxRunes))
			} else if v, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](p); ok {
				fmt.Fprintf(&b, "[tool_call %s] %s %s\n", v.ToolCallID, v.ToolName, clip(v.Input, maxRunes))
			} else if v, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](p); ok {
				fmt.Fprintf(&b, "[tool_result %s] %s\n", v.ToolCallID, clip(transcriptOutput(v.Output), maxRunes))
			} else if v, ok := fantasy.AsMessagePart[fantasy.FilePart](p); ok {
				fmt.Fprintf(&b, "[%s] <file %s %s>\n", m.Role, v.Filename, v.MediaType)
			}
		}
	}
	return b.String()
}

func transcriptOutput(o fantasy.ToolResultOutputContent) string {
	if v, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](o); ok {
		return v.Text + " <" + v.MediaType + ">"
	}
	return outputText(o)
}

func clip(s string, maxRunes int) string {
	r := []rune(s)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return s
	}
	half := maxRunes / 2
	return string(r[:half]) + fmt.Sprintf("\n…（省略 %d 字）…\n", len(r)-2*half) + string(r[len(r)-half:])
}
