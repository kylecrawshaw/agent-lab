package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// waitRecord is one approval that waits for a decision, kept on disk so its
// reminder and timeout survive a restart.
type waitRecord struct {
	Channel string    `json:"channel"`
	TS      string    `json:"ts"`
	Thread  string    `json:"thread"`
	Pending pending   `json:"pending"`
	Posted  time.Time `json:"posted"`
}

// WaitStore keeps pending approvals in one JSON file. It is small (one entry
// per open approval) and written whole, through a rename, on every change.
type WaitStore struct {
	path string
	mu   sync.Mutex
}

// OpenWaitStore uses dir/approvals.json, creating dir if needed.
func OpenWaitStore(dir string) (*WaitStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &WaitStore{path: filepath.Join(dir, "approvals.json")}, nil
}

func (s *WaitStore) load() (map[string]waitRecord, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]waitRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]waitRecord{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *WaitStore) save(m map[string]waitRecord) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *WaitStore) put(key string, r waitRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	m[key] = r
	return s.save(m)
}

func (s *WaitStore) delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	return s.save(m)
}

func (s *WaitStore) all() (map[string]waitRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

// RestoreWaits re-arms the reminder and timeout of every approval that was
// waiting when the bot stopped. One whose time has passed is handled now.
func (h *Handler) RestoreWaits(ctx context.Context) {
	if h.Waits == nil {
		return
	}
	if h.now == nil {
		h.now = time.Now
	}
	recs, err := h.Waits.all()
	if err != nil {
		h.Log.Error("read pending approvals", "error", err)
		return
	}
	for _, r := range recs {
		h.watchAt(ctx, r.Channel, r.TS, r.Thread, r.Pending, r.Posted)
	}
	if len(recs) > 0 {
		h.Log.Info("pending approvals restored", "count", len(recs))
	}
}
