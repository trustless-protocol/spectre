package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	stateVersion = 1
	// onceKeep is how long a sent once alert is remembered, so a rescan of
	// the same event within that time is not re-sent.
	onceKeep = 30 * 24 * time.Hour
	// maxPending bounds the once alerts waiting for delivery.
	maxPending = 500
)

// alertState is one firing (or just resolved) alert.
type alertState struct {
	Check        string    `json:"check"`
	Key          string    `json:"key"`
	Severity     string    `json:"severity"`
	Message      string    `json:"message"`
	Since        time.Time `json:"since"`
	LastSent     time.Time `json:"last_sent,omitzero"`     // zero: no send succeeded yet
	SentSeverity string    `json:"sent_severity,omitzero"` // severity of the last successful send
	Resolved     bool      `json:"resolved,omitzero"`      // cleared; the resolved message is still owed
}

// pendingEvent is a once alert not delivered yet. Its check has already moved
// its cursor past the event, so this entry is the only copy.
type pendingEvent struct {
	Check    string    `json:"check"`
	Key      string    `json:"key"`
	Severity string    `json:"severity"`
	Message  string    `json:"message"`
	Seen     time.Time `json:"seen"`
}

type stateFile struct {
	Version          int                        `json:"version"`
	Alerts           map[string]*alertState     `json:"alerts"`
	OnceSent         map[string]time.Time       `json:"once_sent"`
	OncePending      []pendingEvent             `json:"once_pending"`
	CheckErrors      map[string]int             `json:"check_errors"`
	LastDailySummary string                     `json:"last_daily_summary"` // YYYY-MM-DD, UTC
	Data             map[string]json.RawMessage `json:"data"`
}

// State is the bot's state file. Checks keep their data in it through the
// chain.Store methods; the engine keeps the alert state. Nothing reaches the
// disk until Commit, which the engine calls once per round after the round's
// messages are sent: a crash mid-round leaves the previous round's state, so
// an event is re-read rather than lost.
type State struct {
	path     string
	readOnly bool

	mu sync.Mutex
	f  stateFile
}

// LoadState reads the state file. A missing file is an empty state; a file
// that does not parse is an error (deleting it resets cursors and alerts,
// which the operator should choose).
func LoadState(path string, readOnly bool) (*State, error) {
	s := &State{path: path, readOnly: readOnly}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read state file: %w", err)
	default:
		if err := json.Unmarshal(data, &s.f); err != nil {
			return nil, fmt.Errorf("state file %s does not parse (fix or delete it): %w", path, err)
		}
		if s.f.Version != stateVersion {
			return nil, fmt.Errorf("state file %s has version %d, want %d", path, s.f.Version, stateVersion)
		}
	}
	s.f.Version = stateVersion
	if s.f.Alerts == nil {
		s.f.Alerts = map[string]*alertState{}
	}
	if s.f.OnceSent == nil {
		s.f.OnceSent = map[string]time.Time{}
	}
	if s.f.CheckErrors == nil {
		s.f.CheckErrors = map[string]int{}
	}
	if s.f.Data == nil {
		s.f.Data = map[string]json.RawMessage{}
	}
	return s, nil
}

// Load implements chain.Store.
func (s *State) Load(key string, v any) (bool, error) {
	s.mu.Lock()
	raw, ok := s.f.Data[key]
	s.mu.Unlock()
	if !ok {
		return false, nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return false, fmt.Errorf("state %s: %w", key, err)
	}
	return true, nil
}

// Save implements chain.Store. The value is copied now; it reaches the disk
// at the next Commit.
func (s *State) Save(key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("state %s: %w", key, err)
	}
	s.mu.Lock()
	s.f.Data[key] = raw
	s.mu.Unlock()
	return nil
}

// Commit writes the state file atomically (0600). Read-only: a no-op.
func (s *State) Commit(now time.Time) error {
	if s.readOnly {
		return nil
	}
	s.mu.Lock()
	for id, at := range s.f.OnceSent {
		if now.Sub(at) > onceKeep {
			delete(s.f.OnceSent, id)
		}
	}
	data, err := json.MarshalIndent(&s.f, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	return writeFileAtomic(s.path, data)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".aio-bot-state-*.tmp")
	if err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("write state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	ok = true
	return nil
}

func alertID(check, key string) string { return check + "/" + key }
