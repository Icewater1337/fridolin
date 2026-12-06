package selfheal

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/fsx"
)

// Store is the log, one JSON line per record, in dir/selfheal.jsonl.
type Store struct {
	mu   sync.Mutex
	path string
}

// NewStore returns the store in dir, which it creates when it writes.
func NewStore(dir string) *Store { return &Store{path: filepath.Join(dir, "selfheal.jsonl")} }

// Add appends r; a zero Time is now.
func (s *Store) Add(r Record) error {
	if r.Time.IsZero() {
		r.Time = time.Now()
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errJoin(err, f.Close())
}

// All returns every record, oldest first. A line that does not parse is
// skipped: a half-written last line must not hide the rest.
func (s *Store) All() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.all()
}

func (s *Store) all() ([]Record, error) {
	f, err := os.Open(s.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

// History is the records of one failure, oldest first.
func (s *Store) History(key string) ([]Record, error) {
	all, err := s.All()
	var out []Record
	for _, r := range all {
		if r.Key == key {
			out = append(out, r)
		}
	}
	return out, err
}

// Recent is the newest limit records, newest first, for the dashboard.
func (s *Store) Recent(limit int) ([]Record, error) {
	all, err := s.All()
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return all, err
}

// Prune drops the records older than keep. It holds the lock from read
// to write, so that a record added meanwhile is not lost.
func (s *Store) Prune(keep time.Duration, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.all()
	if err != nil || len(all) == 0 {
		return err
	}
	kept := 0
	var b []byte
	for _, r := range all {
		if now.Sub(r.Time) <= keep {
			line, _ := json.Marshal(r)
			b = append(append(b, line...), '\n')
			kept++
		}
	}
	if kept == len(all) {
		return nil // nothing to drop: no rewrite on every doctor tick
	}
	return fsx.WriteFileAtomic(s.path, b, 0o600, false)
}

func errJoin(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
