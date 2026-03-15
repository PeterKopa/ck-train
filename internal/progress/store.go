package progress

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type CheckResult struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail,omitempty"`
}

type Entry struct {
	StartedAt      *time.Time    `json:"startedAt,omitempty"`
	LastCheckedAt  *time.Time    `json:"lastCheckedAt,omitempty"`
	SolvedAt       *time.Time    `json:"solvedAt,omitempty"`
	HintLevel      int           `json:"hintLevel,omitempty"`
	SolutionViewed bool          `json:"solutionViewed,omitempty"`
	LastResults    []CheckResult `json:"lastResults,omitempty"`
}

type State struct {
	Entries map[string]Entry `json:"entries"`
}

type Store struct {
	path  string
	mu    sync.Mutex
	state State
}

func NewStore(path string) (*Store, error) {
	store := &Store{path: path, state: State{Entries: map[string]Entry{}}}
	if err := store.load(); err != nil {
		return nil, err
	}

	return store, nil
}

func (s *Store) Get(id string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.state.Entries[id]
	if !ok {
		return Entry{}
	}

	if entry.StartedAt != nil {
		startedAt := *entry.StartedAt
		entry.StartedAt = &startedAt
	}
	if entry.LastCheckedAt != nil {
		lastCheckedAt := *entry.LastCheckedAt
		entry.LastCheckedAt = &lastCheckedAt
	}
	if entry.SolvedAt != nil {
		solvedAt := *entry.SolvedAt
		entry.SolvedAt = &solvedAt
	}
	entry.LastResults = append([]CheckResult(nil), entry.LastResults...)
	return entry
}

func (s *Store) Start(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	entry := s.state.Entries[id]
	entry.StartedAt = &now
	entry.LastCheckedAt = nil
	entry.SolvedAt = nil
	entry.HintLevel = 0
	entry.SolutionViewed = false
	entry.LastResults = nil
	s.state.Entries[id] = entry

	return s.saveLocked()
}

func (s *Store) RecordReset(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	entry := s.state.Entries[id]
	entry.StartedAt = &now
	entry.LastCheckedAt = nil
	entry.LastResults = nil
	s.state.Entries[id] = entry

	return s.saveLocked()
}

func (s *Store) RecordHint(id string, level int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry := s.state.Entries[id]
	if level > entry.HintLevel {
		entry.HintLevel = level
	}
	s.state.Entries[id] = entry

	return s.saveLocked()
}

func (s *Store) RecordSolution(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry := s.state.Entries[id]
	entry.SolutionViewed = true
	s.state.Entries[id] = entry

	return s.saveLocked()
}

func (s *Store) RecordVerification(id string, results []CheckResult, solved bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	entry := s.state.Entries[id]
	entry.LastCheckedAt = &now
	entry.LastResults = append([]CheckResult(nil), results...)
	if solved {
		entry.SolvedAt = &now
	}
	s.state.Entries[id] = entry

	return s.saveLocked()
}

func (s *Store) load() error {
	content, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	if len(content) == 0 {
		return nil
	}

	if err := json.Unmarshal(content, &s.state); err != nil {
		return err
	}

	if s.state.Entries == nil {
		s.state.Entries = map[string]Entry{}
	}

	return nil
}

func (s *Store) saveLocked() error {
	content, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	file, err := os.CreateTemp(dir, filepath.Base(s.path)+".*.tmp")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() {
		_ = os.Remove(tempPath)
	}()

	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}

	return os.Rename(tempPath, s.path)
}
