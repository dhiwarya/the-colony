// Package store keeps the daemon's data as small JSON files and a JSON
// Lines history in one folder (design 1.2, 2.5). Every file write is atomic.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// File names.
const (
	settingsFile = "settings.json"
	projectsFile = "projects.json"
	keysFile     = "push-keys.json"
	subsFile     = "subscriptions.json"
	notifiedFile = "notified.json"
	historyFile  = "history.jsonl"
	fileVersion  = 1
)

// Store is safe for concurrent use.
type Store struct {
	dir        string
	maxHistory int
	mu         sync.Mutex
	histLines  int // lines in history.jsonl, -1 until counted
}

// Open uses dir (created 0700 if missing).
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir, maxHistory: api.MaxHistory, histLines: -1}, nil
}

// Dir returns the store's folder.
func (s *Store) Dir() string { return s.dir }

// SetMaxHistory changes the history limit (tests).
func (s *Store) SetMaxHistory(n int) { s.maxHistory = n }

type envelope[T any] struct {
	Version int `json:"version"`
	Data    T   `json:"data"`
}

func read[T any](s *Store, name string) (T, bool, error) {
	var zero T
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	var e envelope[T]
	if err := json.Unmarshal(b, &e); err != nil {
		return zero, false, fmt.Errorf("%s: %w", name, err)
	}
	if e.Version != fileVersion {
		return zero, false, fmt.Errorf("%s: unsupported version %d", name, e.Version)
	}
	return e.Data, true, nil
}

func write[T any](s *Store, name string, v T) error {
	b, err := json.MarshalIndent(envelope[T]{Version: fileVersion, Data: v}, "", "  ")
	if err != nil {
		return err
	}
	return session.WriteFileAtomic(filepath.Join(s.dir, name), append(b, '\n'))
}

// Settings returns the settings (ok false if none are stored yet).
func (s *Store) Settings() (api.Settings, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return read[api.Settings](s, settingsFile)
}

// PutSettings stores the settings.
func (s *Store) PutSettings(v api.Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return write(s, settingsFile, v)
}

// Projects returns the projects sorted by name.
func (s *Store) Projects() ([]api.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, _, err := read[[]api.Project](s, projectsFile)
	return ps, err
}

// PutProject adds or replaces a project by ID.
func (s *Store) PutProject(p api.Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, _, err := read[[]api.Project](s, projectsFile)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ps, func(x api.Project) bool { return x.ID == p.ID })
	if i >= 0 {
		ps[i] = p
	} else {
		ps = append(ps, p)
	}
	slices.SortStableFunc(ps, func(a, b api.Project) int {
		if a.Name != b.Name {
			if a.Name < b.Name {
				return -1
			}
			return 1
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return write(s, projectsFile, ps)
}

// DeleteProject removes a project; it reports whether it existed.
func (s *Store) DeleteProject(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, _, err := read[[]api.Project](s, projectsFile)
	if err != nil {
		return false, err
	}
	n := len(ps)
	ps = slices.DeleteFunc(ps, func(x api.Project) bool { return x.ID == id })
	if len(ps) == n {
		return false, nil
	}
	return true, write(s, projectsFile, ps)
}

// Keys returns the push keys (ok false if none).
func (s *Store) Keys() (api.PushKeys, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return read[api.PushKeys](s, keysFile)
}

// PutKeys stores the push keys.
func (s *Store) PutKeys(k api.PushKeys) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return write(s, keysFile, k)
}

// Subscriptions returns all push subscriptions.
func (s *Store) Subscriptions() ([]api.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _, err := read[[]api.Subscription](s, subsFile)
	return v, err
}

// PutSubscription adds or replaces a subscription by device ID.
func (s *Store) PutSubscription(sub api.Subscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _, err := read[[]api.Subscription](s, subsFile)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(v, func(x api.Subscription) bool { return x.DeviceID == sub.DeviceID }); i >= 0 {
		v[i] = sub
	} else {
		v = append(v, sub)
	}
	slices.SortFunc(v, func(a, b api.Subscription) int {
		switch {
		case a.DeviceID < b.DeviceID:
			return -1
		case a.DeviceID > b.DeviceID:
			return 1
		}
		return 0
	})
	return write(s, subsFile, v)
}

// DeleteSubscription removes a subscription by device ID.
func (s *Store) DeleteSubscription(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _, err := read[[]api.Subscription](s, subsFile)
	if err != nil {
		return err
	}
	n := len(v)
	v = slices.DeleteFunc(v, func(x api.Subscription) bool { return x.DeviceID == deviceID })
	if len(v) == n {
		return nil
	}
	return write(s, subsFile, v)
}

// ClearSubscriptions removes all subscriptions (after a key change).
func (s *Store) ClearSubscriptions() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return write(s, subsFile, []api.Subscription{})
}

// Notified returns the last notified state per session.
func (s *Store) Notified() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _, err := read[map[string]string](s, notifiedFile)
	if v == nil {
		v = map[string]string{}
	}
	return v, err
}

// PutNotified replaces the notified map.
func (s *Store) PutNotified(m map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return write(s, notifiedFile, m)
}

// AppendHistory adds one record. When the file holds more than twice the
// limit, it is rewritten with the newest records only.
func (s *Store) AppendHistory(r api.SessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, historyFile)
	if s.histLines < 0 {
		recs, err := s.readHistory()
		if err != nil {
			return err
		}
		s.histLines = len(recs)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n')) // one write per record
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	s.histLines++
	if s.histLines > 2*s.maxHistory {
		return s.compact()
	}
	return nil
}

func (s *Store) compact() error {
	recs, err := s.readHistory()
	if err != nil {
		return err
	}
	if len(recs) > s.maxHistory {
		recs = recs[len(recs)-s.maxHistory:]
	}
	var b bytes.Buffer
	for _, r := range recs {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := session.WriteFileAtomic(filepath.Join(s.dir, historyFile), b.Bytes()); err != nil {
		return err
	}
	s.histLines = len(recs)
	return nil
}

// readHistory returns all records in file order, skipping lines that don't
// parse (a torn last line after a crash).
func (s *Store) readHistory() ([]api.SessionRecord, error) {
	f, err := os.Open(filepath.Join(s.dir, historyFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []api.SessionRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r api.SessionRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

// History returns up to limit records, newest first, from the last
// maxHistory records.
func (s *Store) History(limit int) ([]api.SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.readHistory()
	if err != nil {
		return nil, err
	}
	if len(recs) > s.maxHistory {
		recs = recs[len(recs)-s.maxHistory:]
	}
	slices.Reverse(recs)
	if limit < len(recs) {
		recs = recs[:limit]
	}
	return recs, nil
}

// HistoryIDs returns the IDs and end times of every record kept.
func (s *Store) HistoryIDs() (map[string]api.SessionRecord, error) {
	recs, err := s.History(s.maxHistory)
	m := map[string]api.SessionRecord{}
	for _, r := range recs {
		if _, seen := m[r.ID]; !seen {
			m[r.ID] = r
		}
	}
	return m, err
}
