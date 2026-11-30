package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// SSE 按 AG-UI 的 HTTP 传输写事件：每个事件一条 data，写完即 flush。
type SSE struct {
	w http.ResponseWriter
	f http.Flusher
}

// NewSSE 设好响应头；w 不支持 flush 时报错，此时还没写任何东西。
func NewSSE(w http.ResponseWriter) (*SSE, error) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("agui: response writer cannot flush")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	return &SSE{w: w, f: f}, nil
}

func (s *SSE) Send(evs ...Event) error {
	for _, e := range evs {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(s.w, "data: %s\n\n", b); err != nil {
			return err
		}
	}
	s.f.Flush()
	return nil
}

// Ping 写一行注释保活，客户端忽略。
func (s *SSE) Ping() error {
	if _, err := fmt.Fprint(s.w, ": ping\n\n"); err != nil {
		return err
	}
	s.f.Flush()
	return nil
}
