package github

import (
	"sync"
	"time"
)

// seen remembers ids (webhook delivery GUIDs, OIDC token jti claims) so the
// same request is not acted on twice. It is the fast, in-memory layer; the
// durable one is kagent, which ignores a repeated A2A messageId, and every
// messageId here is derived from the same id.
//
// An id is claimed before dispatch and kept only if dispatch succeeded, so a
// delivery that failed can be redelivered from GitHub's UI, which resends the
// same delivery GUID.
type seen struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	now   func() time.Time
	items map[string]seenItem
}

type seenItem struct {
	until   time.Time
	pending bool
}

func newSeen(ttl time.Duration, max int, now func() time.Time) *seen {
	return &seen{ttl: ttl, max: max, now: now, items: map[string]seenItem{}}
}

// claim returns false if id is already done or in flight. until, when
// non-zero and earlier than the default TTL, shortens how long the id is kept
// (an OIDC token is useless after it expires anyway).
func (s *seen) claim(id string, until time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if it, ok := s.items[id]; ok && now.Before(it.until) {
		return false
	}
	if len(s.items) >= s.max {
		s.sweep(now)
	}
	if len(s.items) >= s.max {
		// Still full of live ids: drop the one that expires first rather
		// than refuse new work. kagent's messageId check still applies.
		var oldest string
		for k, it := range s.items {
			if oldest == "" || it.until.Before(s.items[oldest].until) {
				oldest = k
			}
		}
		delete(s.items, oldest)
	}
	exp := now.Add(s.ttl)
	if !until.IsZero() && until.Before(exp) {
		exp = until
	}
	s.items[id] = seenItem{until: exp, pending: true}
	return true
}

// finish records the outcome of a claimed id: kept on success, forgotten on
// failure so a retry can go through.
func (s *seen) finish(id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok {
		delete(s.items, id)
		return
	}
	if it, found := s.items[id]; found {
		it.pending = false
		s.items[id] = it
	}
}

func (s *seen) sweep(now time.Time) {
	for k, it := range s.items {
		if !now.Before(it.until) {
			delete(s.items, k)
		}
	}
}
