package loop

import (
	"crypto/sha256"
	"io"

	"charm.land/fantasy"
)

// 照 crush 的 loop_detection：最近 repeatWindow 步里同一组调用（名字、参数、结果都相同）出现超过 repeatMax 次即判定陷入循环。
const (
	repeatWindow = 10
	repeatMax    = 5
)

type repeatDetector struct{ sigs [][sha256.Size]byte }

func (d *repeatDetector) add(calls []fantasy.ToolCallContent, results []fantasy.ToolResultContent) bool {
	byID := make(map[string]fantasy.ToolResultOutputContent, len(results))
	for _, r := range results {
		byID[r.ToolCallID] = r.Result
	}
	h := sha256.New()
	for _, c := range calls {
		io.WriteString(h, c.ToolName)
		io.WriteString(h, "\x00")
		io.WriteString(h, c.Input)
		io.WriteString(h, "\x00")
		io.WriteString(h, outputText(byID[c.ToolCallID]))
		if v, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](byID[c.ToolCallID]); ok {
			io.WriteString(h, v.Data)
		}
		io.WriteString(h, "\x00")
	}
	var sig [sha256.Size]byte
	h.Sum(sig[:0])
	d.sigs = append(d.sigs, sig)
	if len(d.sigs) > repeatWindow {
		d.sigs = d.sigs[1:]
	}
	if len(d.sigs) < repeatWindow {
		return false
	}
	n := 0
	for _, s := range d.sigs {
		if s == sig {
			n++
		}
	}
	return n > repeatMax
}
