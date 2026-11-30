package loop

import (
	"context"
	"fmt"
	"strings"
)

// 工具结果文本的上限，超出即只留首尾（见 Clip），全文经 Agent.Spill 存档。
const (
	MaxResultBytes = 30000
	MaxResultLines = 2000
)

// ClipBytes / ClipLines 是截断后首尾合计的预算，比上限略小，给截断标记和工具自己附加的几行留出余量。
// 自己先截断的工具按它截，结果就不会再被存档一次。
const (
	ClipBytes = MaxResultBytes - 1024
	ClipLines = MaxResultLines - 20
)

func Oversized(s string) bool {
	return len(s) > MaxResultBytes || strings.Count(s, "\n") >= MaxResultLines
}

// Clip 保留首尾各约一半，中间换成截断标记；path 是全文存档的路径，空即没存。
func Clip(s, path string) string {
	head, tail, lines := headAndTail(s, ClipBytes/2, ClipLines/2)
	what := fmt.Sprintf("%d lines", lines)
	if lines <= 0 {
		what = fmt.Sprintf("%d bytes", len(s)-len(head)-len(tail))
	}
	return head + "\n\n" + Marker(what, path) + "\n\n" + tail
}

// Marker 是截断标记，自己截断的工具可用同样的格式。
func Marker(what, path string) string {
	if path == "" {
		return fmt.Sprintf("... [%s truncated] ...", what)
	}
	return fmt.Sprintf("... [%s truncated, full output: %s] ...", what, path)
}

// headAndTail 照 crush 的 shell.headAndTail：从两头按行取，行数与字节都不超预算；单行就超预算时截这一行。
// lines 是中间整行丢掉的行数，截了单行时为 0。
func headAndTail(s string, bytes, lines int) (head, tail string, omitted int) {
	ls := strings.Split(s, "\n")
	first, last := 0, len(ls)
	var hb, tb int
	for first < last {
		if first < lines && hb+len(ls[first])+1 <= bytes {
			hb += len(ls[first]) + 1
			first++
			continue
		}
		if len(ls)-last < lines && tb+len(ls[last-1])+1 <= bytes {
			tb += len(ls[last-1]) + 1
			last--
			continue
		}
		break
	}
	head, tail, omitted = strings.Join(ls[:first], "\n"), strings.Join(ls[last:], "\n"), last-first
	if head == "" || tail == "" {
		omitted = 0
	}
	if head == "" {
		head = strings.ToValidUTF8(ls[0][:min(len(ls[0]), bytes)], "")
	}
	if tail == "" {
		l := ls[len(ls)-1]
		tail = strings.ToValidUTF8(l[max(len(l)-bytes, 0):], "")
	}
	return head, tail, omitted
}

func (r *run) overflow(ctx context.Context, s string) string {
	if !Oversized(s) {
		return s
	}
	path := ""
	if r.a.Spill != nil {
		if p, err := r.a.Spill(ctx, s); err == nil {
			path = p
		}
	}
	return Clip(s, path)
}
