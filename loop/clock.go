package loop

import (
	"errors"
	"strings"
	"time"

	"charm.land/fantasy"
)

var (
	// Location 是 TimeTag 的时区，默认本机时区；进程启动时设一次。
	Location = time.Local
	now      = time.Now
)

func Now() time.Time { return now() }

const (
	timeOpen  = "<current_time>"
	timeClose = "</current_time>"
)

func FormatTime(t time.Time) string {
	return t.In(Location).Format("2006-01-02T15:04:05.000Z07:00 Monday")
}

// TimeTag 附在工具结果与用户消息末尾，随消息落库，回放时原样不变，不影响前缀缓存。
func TimeTag(t time.Time) string { return timeOpen + FormatTime(t) + timeClose }

func IsTimeTag(s string) bool {
	return strings.HasPrefix(s, timeOpen) && strings.HasSuffix(s, timeClose) && !strings.Contains(s, "\n")
}

// StampUser 在用户消息末尾追加一段只有时间的 text part（AG-UI 输出时去掉）。
func StampUser(m fantasy.Message, t time.Time) fantasy.Message {
	parts := make([]fantasy.MessagePart, len(m.Content), len(m.Content)+1)
	copy(parts, m.Content)
	m.Content = append(parts, fantasy.TextPart{Text: TimeTag(t)})
	return m
}

func stampResult(res fantasy.ToolResultContent, t time.Time) fantasy.ToolResultContent {
	tag := TimeTag(t)
	join := func(s string) string {
		if s == "" {
			return tag
		}
		return s + "\n\n" + tag
	}
	switch o := res.Result.(type) {
	case fantasy.ToolResultOutputContentText:
		o.Text = join(o.Text)
		res.Result = o
	case fantasy.ToolResultOutputContentMedia:
		o.Text = join(o.Text)
		res.Result = o
	case fantasy.ToolResultOutputContentError:
		msg := ""
		if o.Error != nil {
			msg = o.Error.Error()
		}
		res.Result = fantasy.ToolResultOutputContentError{Error: errors.New(join(msg))}
	}
	return res
}
