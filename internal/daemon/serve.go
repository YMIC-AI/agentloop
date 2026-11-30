package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/ymic-ai/agentloop/loop"
)

// Protocol 变了就加一，SDK 握手时校验。
const Protocol = 1

// 输入行：init（必须是第一行）、run、cancel；stdin 关闭即取消当前轮并退出。
type input struct {
	Op     string `json:"op"`
	Config Config `json:"config"`
	Prompt string `json:"prompt"`
}

// 输出行：ready（回应 init）、event（run 进行中）、done（run 结束）。
type output struct {
	Type     string      `json:"type"`
	Protocol int         `json:"protocol,omitempty"`
	Event    *loop.Event `json:"event,omitempty"`
	Result   *Result     `json:"result,omitempty"`
	Error    string      `json:"error,omitempty"`
}

type writer struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (w *writer) send(o output) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.enc.Encode(o)
}

func Serve(r io.Reader, w io.Writer) error {
	dec := json.NewDecoder(r)
	out := &writer{enc: json.NewEncoder(w)}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	var in input
	if err := dec.Decode(&in); err != nil {
		return fmt.Errorf("read init: %w", err)
	}
	if in.Op != "init" {
		return fmt.Errorf("first op must be init, got %q", in.Op)
	}
	engine, err := New(ctx, in.Config)
	if err != nil {
		out.send(output{Type: "ready", Protocol: Protocol, Error: err.Error()})
		return nil
	}
	defer engine.Close()
	out.send(output{Type: "ready", Protocol: Protocol})

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		cancel context.CancelFunc
	)
	defer wg.Wait()
	defer stop()
	for {
		var in input
		if err := dec.Decode(&in); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read: %w", err)
		}
		switch in.Op {
		case "run":
			mu.Lock()
			if cancel != nil {
				mu.Unlock()
				out.send(output{Type: "done", Error: "a run is already in progress"})
				continue
			}
			runCtx, runCancel := context.WithCancel(ctx)
			cancel = runCancel
			mu.Unlock()
			wg.Add(1)
			go func(prompt string) {
				defer wg.Done()
				res, err := engine.Run(runCtx, prompt, func(e loop.Event) { out.send(output{Type: "event", Event: &e}) })
				mu.Lock()
				cancel = nil
				mu.Unlock()
				runCancel()
				done := output{Type: "done", Result: &res}
				if err != nil {
					done.Error = err.Error()
				}
				out.send(done)
			}(in.Prompt)
		case "cancel":
			mu.Lock()
			if cancel != nil {
				cancel()
			}
			mu.Unlock()
		default:
			return fmt.Errorf("unknown op %q", in.Op)
		}
	}
}
