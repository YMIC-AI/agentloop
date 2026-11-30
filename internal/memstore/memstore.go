// Package memstore 是 session.Store 与 session.History 的内存实现，供测试用。
package memstore

import (
	"context"
	"slices"
	"strconv"
	"sync"

	"charm.land/fantasy"
	"github.com/ymic-ai/agentloop/loop"
)

type Store struct {
	mu       sync.Mutex
	sessions map[string]*session
}

// session 的 log 是全部原始消息，live 是生效历史。
type session struct {
	log    []loop.Msg
	live   []fantasy.Message
	tokens int64
	ids    map[string]bool
}

func New() *Store { return &Store{sessions: map[string]*session{}} }

func (s *Store) get(id string) *session {
	ss := s.sessions[id]
	if ss == nil {
		ss = &session{ids: map[string]bool{}}
		s.sessions[id] = ss
	}
	return ss
}

func (s *Store) Load(_ context.Context, id string) ([]fantasy.Message, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.get(id)
	return slices.Clone(ss.live), ss.tokens, nil
}

func (s *Store) Append(_ context.Context, id string, msgs []loop.Msg) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.get(id)
	for _, m := range msgs {
		ss.log = append(ss.log, m)
		ss.live = append(ss.live, m.Message)
		ss.ids[m.ID] = true
	}
	return nil
}

func (s *Store) Compact(_ context.Context, id string, summary fantasy.Message, tokens int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.get(id)
	ss.live = nil
	if len(summary.Content) > 0 {
		ss.live = []fantasy.Message{summary}
	}
	ss.tokens = tokens
	return nil
}

func (s *Store) SetContextTokens(_ context.Context, id string, n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(id).tokens = n
	return nil
}

func (s *Store) Has(_ context.Context, id string, ids []string) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.get(id)
	out := map[string]bool{}
	for _, x := range ids {
		if ss.ids[x] {
			out[x] = true
		}
	}
	return out, nil
}

// History 的游标是消息在 log 里的下标。
func (s *Store) History(_ context.Context, id, before string, limit int) ([]loop.Msg, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	log := s.get(id).log
	end := len(log)
	if n, err := strconv.Atoi(before); err == nil && n >= 0 && n < end {
		end = n
	}
	start := max(0, end-limit)
	next := ""
	if start > 0 {
		next = strconv.Itoa(start)
	}
	return slices.Clone(log[start:end]), next, nil
}
