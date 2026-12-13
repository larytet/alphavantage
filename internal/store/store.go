// Package store keeps cache entries as one file per key and a small in-memory
// index. Bodies are read from disk on demand.
package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Entry is one cached response.
type Entry struct {
	Key         string
	Fetched     time.Time
	Expires     time.Time
	ContentType string
	Body        []byte
}

type header struct {
	Key     string `json:"key"`
	Fetched int64  `json:"fetched"`
	Expires int64  `json:"expires"`
	CT      string `json:"ct"`
	Len     int    `json:"len"`
}

type meta struct {
	file    string
	size    int64
	expires time.Time
}

// Store is safe for concurrent use.
type Store struct {
	dir      string
	maxBytes int64
	staleMax time.Duration
	now      func() time.Time

	mu    sync.RWMutex
	idx   map[string]*meta
	total int64
}

// Open creates the directory if needed and indexes existing entries. Corrupt
// files and leftovers of interrupted writes are removed.
func Open(dir string, maxBytes int64, staleMax time.Duration, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, maxBytes: maxBytes, staleMax: staleMax, now: now, idx: map[string]*meta{}}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		name := f.Name()
		path := filepath.Join(dir, name)
		switch {
		case strings.Contains(name, ".tmp"):
			os.Remove(path)
		case strings.HasSuffix(name, ".av"):
			h, size, err := readHeader(path)
			if err != nil || name != fileName(h.Key) {
				os.Remove(path)
				continue
			}
			s.idx[h.Key] = &meta{file: name, size: size, expires: time.Unix(0, h.Expires)}
			s.total += size
		}
	}
	return s, nil
}

func fileName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]) + ".av"
}

func readHeader(path string) (header, int64, error) {
	var h header
	f, err := os.Open(path)
	if err != nil {
		return h, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return h, 0, err
	}
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil {
		return h, 0, err
	}
	if err := json.Unmarshal(line, &h); err != nil {
		return h, 0, err
	}
	if st.Size() != int64(len(line)+h.Len) {
		return h, 0, errors.New("size mismatch")
	}
	return h, st.Size(), nil
}

// Get returns the entry for key, fresh or expired. Entries older than
// expiry+staleMax are treated as absent.
func (s *Store) Get(key string) (Entry, bool) {
	s.mu.RLock()
	m := s.idx[key]
	s.mu.RUnlock()
	if m == nil {
		return Entry{}, false
	}
	if s.now().After(m.expires.Add(s.staleMax)) {
		s.remove(key)
		return Entry{}, false
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, m.file))
	if err != nil {
		s.remove(key)
		return Entry{}, false
	}
	nl := bytes.IndexByte(raw, '\n')
	var h header
	if nl < 0 || json.Unmarshal(raw[:nl], &h) != nil || h.Key != key || len(raw)-nl-1 != h.Len {
		s.remove(key)
		return Entry{}, false
	}
	return Entry{
		Key: key, Fetched: time.Unix(0, h.Fetched), Expires: time.Unix(0, h.Expires),
		ContentType: h.CT, Body: raw[nl+1:],
	}, true
}

func (s *Store) remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(key)
}

func (s *Store) removeLocked(key string) {
	if m := s.idx[key]; m != nil {
		os.Remove(filepath.Join(s.dir, m.file))
		s.total -= m.size
		delete(s.idx, key)
	}
}

// Put writes the entry atomically and then trims the cache to its size cap.
func (s *Store) Put(e Entry) error {
	hb, _ := json.Marshal(header{Key: e.Key, Fetched: e.Fetched.UnixNano(), Expires: e.Expires.UnixNano(), CT: e.ContentType, Len: len(e.Body)})
	data := append(append(hb, '\n'), e.Body...)
	name := fileName(e.Key)
	tmp, err := os.CreateTemp(s.dir, name+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), filepath.Join(s.dir, name))
	}
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.idx[e.Key]; old != nil {
		s.total -= old.size
	}
	s.idx[e.Key] = &meta{file: name, size: int64(len(data)), expires: e.Expires}
	s.total += int64(len(data))
	s.trimLocked(e.Key)
	return nil
}

// trimLocked drops entries past their stale window, then the oldest expiry first
// until the cache fits. The entry just written (keep) goes last.
func (s *Store) trimLocked(keep string) {
	now := s.now()
	for k, m := range s.idx {
		if k != keep && now.After(m.expires.Add(s.staleMax)) {
			s.removeLocked(k)
		}
	}
	for s.maxBytes > 0 && s.total > s.maxBytes && len(s.idx) > 1 {
		var oldest string
		var at time.Time
		for k, m := range s.idx {
			if k != keep && (oldest == "" || m.expires.Before(at)) {
				oldest, at = k, m.expires
			}
		}
		s.removeLocked(oldest)
	}
}

// Stats returns the number of entries and their size on disk.
func (s *Store) Stats() (entries int, bytes int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.idx), s.total
}

// Writable reports whether the cache directory accepts new files.
func (s *Store) Writable() error {
	f, err := os.CreateTemp(s.dir, "health.tmp")
	if err != nil {
		return fmt.Errorf("cache dir not writable: %w", err)
	}
	f.Close()
	return os.Remove(f.Name())
}
