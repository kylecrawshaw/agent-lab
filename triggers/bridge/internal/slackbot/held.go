package slackbot

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Limits of held messages: a message waits as long as its sign-in link
// lives, and a person can have only a few waiting at once.
const (
	heldTTL     = 10 * time.Minute
	maxHeld     = 5
	heldForgets = 24 * time.Hour // records this old are purged unseen
)

// Kinds of held message.
const (
	heldMessage = "message" // a message to route as if it had just arrived
	heldRetry   = "retry"   // a Retry click: Agent and Text are already chosen
	// heldRerun is a turn that ran without a vendor the person had not
	// connected, kept for the Run again button (see connect.go). It does not
	// wait on a sign-in: takeUser leaves it, and it is not counted in maxHeld.
	heldRerun = "rerun"
)

// errTooManyHeld means the person already has maxHeld messages waiting.
var errTooManyHeld = errors.New("too many messages waiting for sign-in")

// heldRecord is a message that waits for its sender to sign in.
type heldRecord struct {
	In     Inbound   `json:"in"`
	Text   string    `json:"text"`
	Kind   string    `json:"kind"`
	Agent  string    `json:"agent,omitempty"`  // heldRetry and heldRerun
	Vendor string    `json:"vendor,omitempty"` // heldRerun only
	Posted time.Time `json:"posted"`
	Seq    int64     `json:"seq"` // arrival order, for messages posted in the same instant
}

// HeldStore keeps messages from people who are not signed in yet, by the
// opaque ref the bot sent with their sign-in link. With a directory it is one
// JSON file (held.json) written through a rename, in the style of WaitStore,
// so a restart between the message and the sign-in loses nothing. Without
// one it keeps them in memory.
type HeldStore struct {
	path string
	mu   sync.Mutex
	mem  map[string]heldRecord
	now  func() time.Time
}

// OpenHeldStore uses dir/held.json, creating dir if needed. An empty dir
// keeps the messages in memory.
func OpenHeldStore(dir string) (*HeldStore, error) {
	if dir == "" {
		return &HeldStore{mem: map[string]heldRecord{}}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &HeldStore{path: filepath.Join(dir, "held.json")}, nil
}

func (s *HeldStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *HeldStore) load() (map[string]heldRecord, error) {
	if s.path == "" {
		out := make(map[string]heldRecord, len(s.mem))
		for k, v := range s.mem {
			out[k] = v
		}
		return out, nil
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]heldRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]heldRecord{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *HeldStore) save(m map[string]heldRecord) error {
	if s.path == "" {
		s.mem = m
		return nil
	}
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

// put holds rec under ref. It refuses a sixth message from one person while
// five still wait.
func (s *HeldStore) put(ref string, rec heldRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	now := s.clock()
	waiting := 0
	var seq int64
	for k, r := range m {
		if now.Sub(r.Posted) > heldForgets {
			delete(m, k)
			continue
		}
		if r.In.User == rec.In.User && r.Kind != heldRerun && now.Sub(r.Posted) <= heldTTL {
			waiting++
		}
		if r.Seq > seq {
			seq = r.Seq
		}
	}
	if waiting >= maxHeld && rec.Kind != heldRerun {
		return errTooManyHeld
	}
	if rec.Posted.IsZero() {
		rec.Posted = now
	}
	rec.Seq = seq + 1
	m[ref] = rec
	return s.save(m)
}

// take removes and returns the message held under ref.
func (s *HeldStore) take(ref string) (heldRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return heldRecord{}, false, err
	}
	r, ok := m[ref]
	if !ok {
		return heldRecord{}, false, nil
	}
	delete(m, ref)
	return r, true, s.save(m)
}

// peek returns the record held under ref and leaves it in place.
func (s *HeldStore) peek(ref string) (heldRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return heldRecord{}, false, err
	}
	r, ok := m[ref]
	return r, ok, nil
}

// forgetUser removes every record of slackUser, Run again records included,
// and returns how many there were (for a sign-out).
func (s *HeldStore) forgetUser(slackUser string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return 0, err
	}
	n := 0
	for k, r := range m {
		if r.In.User == slackUser {
			delete(m, k)
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, s.save(m)
}

// takeUser removes every message held for slackUser's sign-in and returns
// them in the order they arrived: those still within heldTTL, and those that
// waited too long. Run again records stay.
func (s *HeldStore) takeUser(slackUser string) (fresh, expired []heldRecord, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return nil, nil, err
	}
	now := s.clock()
	var mine []heldRecord
	for k, r := range m {
		if r.In.User != slackUser || r.Kind == heldRerun {
			continue
		}
		mine = append(mine, r)
		delete(m, k)
	}
	if len(mine) == 0 {
		return nil, nil, nil
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].Posted.Equal(mine[j].Posted) {
			return mine[i].Posted.Before(mine[j].Posted)
		}
		return mine[i].Seq < mine[j].Seq
	})
	for _, r := range mine {
		if now.Sub(r.Posted) > heldTTL {
			expired = append(expired, r)
		} else {
			fresh = append(fresh, r)
		}
	}
	return fresh, expired, s.save(m)
}
