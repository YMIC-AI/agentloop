package agentloop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sse(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"id\":\"t\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n", text)
	io.WriteString(w, "data: {\"id\":\"t\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
	io.WriteString(w, "data: [DONE]\n\n")
}

func newClient(t *testing.T, url string) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := New(ctx, Config{BaseURL: url + "/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestRunKeepsHistoryAndStreams(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		i := n.Add(1)
		if i == 2 && !strings.Contains(string(body), "answer 1") {
			t.Errorf("second request lacks history: %s", body)
		}
		sse(w, fmt.Sprintf("answer %d", i))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)

	var deltas []string
	res, err := c.Run(context.Background(), "q1", func(e Event) {
		if e.Type == "text_delta" {
			deltas = append(deltas, e.Delta)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "answer 1" || res.Steps != 1 || res.Usage.OutputTokens != 2 || strings.Join(deltas, "") != "answer 1" {
		t.Fatalf("res = %+v, deltas = %q", res, deltas)
	}
	res, err = c.Run(context.Background(), "q2", nil)
	if err != nil || res.Text != "answer 2" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// hang 让模型请求一直挂着，直到客户端断开
func hang(started chan<- struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		// 读完请求体，服务端才会察觉客户端断开
		io.ReadAll(r.Body)
		<-r.Context().Done()
	})
}

func TestRunCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	var answer atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answer.Load() {
			sse(w, "ok")
			return
		}
		hang(started).ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	if _, err := c.Run(ctx, "q", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	// 取消后会话仍可用
	answer.Store(true)
	if res, err := c.Run(context.Background(), "again", nil); err != nil || res.Text != "ok" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestCloseDuringRun(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(hang(started))
	defer srv.Close()
	c := newClient(t, srv.URL)

	go func() { <-started; c.Close() }()
	if _, err := c.Run(context.Background(), "q", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.Run(context.Background(), "q", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("after close err = %v", err)
	}
}

func TestNewError(t *testing.T) {
	_, err := New(context.Background(), Config{BaseURL: "http://127.0.0.1:1/v1"})
	if err == nil || !strings.Contains(err.Error(), "model is required") {
		t.Fatalf("err = %v", err)
	}
}

func TestQueuedRunHonorsCtx(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(hang(started))
	defer srv.Close()
	c := newClient(t, srv.URL)

	first := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), "q1", nil)
		first <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Run(ctx, "q2", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	c.Close()
	if err := <-first; !errors.Is(err, ErrClosed) {
		t.Fatalf("first err = %v", err)
	}
}

func TestCanceledRunSkipsHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "q1") {
			t.Errorf("canceled prompt in history: %s", body)
		}
		sse(w, "ok")
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Run(ctx, "q1", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if res, err := c.Run(context.Background(), "q2", nil); err != nil || res.Text != "ok" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestRejectedPromptSkipsHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "bad") {
			if strings.Contains(string(body), "q2") {
				t.Errorf("rejected prompt kept in history: %s", body)
			}
			http.Error(w, `{"error":{"message":"rejected"}}`, http.StatusBadRequest)
			return
		}
		sse(w, "ok")
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)

	if _, err := c.Run(context.Background(), "bad", nil); err == nil {
		t.Fatal("want error")
	}
	if res, err := c.Run(context.Background(), "q2", nil); err != nil || res.Text != "ok" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestRunAfterKill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sse(w, "ok") }))
	defer srv.Close()
	c := newClient(t, srv.URL)

	c.kill()
	<-c.exited
	if _, err := c.Run(context.Background(), "q", nil); !errors.Is(err, ErrKilled) {
		t.Fatalf("err = %v", err)
	}
}

func TestExitErrHasStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sse(w, "ok") }))
	defer srv.Close()
	c := newClient(t, srv.URL)

	c.cmd.Process.Kill()
	<-c.exited
	_, err := c.Run(context.Background(), "q", nil)
	if err == nil || !strings.Contains(err.Error(), "agentloopd exited (") {
		t.Fatalf("err = %v", err)
	}
	t.Log(err)
}
