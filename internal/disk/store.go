// Package disk caches complete release files in a private POSIX directory.
package disk

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Meta describes a published file. Lookup returns a private copy of Header.
type Meta struct {
	Header http.Header
	Size   int64
	Stored time.Time
}

type entry struct {
	Meta
	id, data, sidecar string
}

type Store struct {
	dir        string
	ttl, stale time.Duration
	now        func() time.Time

	mu                    sync.Mutex
	limit, used, reserved int64
	order                 uint64
	items                 map[string]*list.Element
	lru                   list.List
}

// Open restores a cache directory owned exclusively by this process.
func Open(dir string, maxBytes int64, ttl, stale time.Duration) (*Store, error) {
	if dir == "" || maxBytes <= 0 || ttl <= 0 || stale < 0 {
		return nil, errors.New("invalid disk cache directory, capacity or lifetime")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("cache path %q must be a directory, not a symlink", dir)
	}
	s := &Store{
		dir: dir, limit: maxBytes, ttl: ttl, stale: stale, now: time.Now,
		items: make(map[string]*list.Element),
	}
	if err := s.restore(); err != nil {
		return nil, err
	}
	return s, nil
}

func digest(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// Sidecars sort oldest first on restart, even when wall clocks tie or go back.
func (s *Store) nextOrder() string {
	s.order++
	return fmt.Sprintf("%020d", s.order)
}

func (s *Store) expired(e *entry, now time.Time) bool {
	return !now.Before(e.Stored.Add(s.ttl).Add(s.stale))
}

// Lookup returns a caller-owned descriptor or nil, and reports whether the
// file is only eligible as a stale fallback. Unlinking never invalidates it.
func (s *Store) Lookup(key string) (*os.File, Meta, bool) {
	id := digest(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	el := s.items[id]
	if el == nil {
		return nil, Meta{}, false
	}
	e := el.Value.(*entry)
	now := s.now()
	if s.expired(e, now) {
		s.remove(el)
		return nil, Meta{}, false
	}
	f, err := openRegular(s.path(e.data), e.Size)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, errInvalidFile) {
			s.remove(el)
		}
		return nil, Meta{}, false
	}
	if s.lru.Front() != el {
		// A hit changes only a directory entry, never rewrites the headers or
		// depends on filesystem timestamp resolution. Keep serving on I/O errors.
		name := s.nextOrder() + "." + e.data + ".json"
		if os.Rename(s.path(e.sidecar), s.path(name)) == nil {
			e.sidecar = name
		}
		s.lru.MoveToFront(el)
	}
	m := e.Meta
	m.Header = m.Header.Clone()
	return f, m, !now.Before(m.Stored.Add(s.ttl))
}

func (s *Store) remove(el *list.Element) error {
	e := el.Value.(*entry)
	// Don't spend bytes we couldn't free. A stray sidecar is harmless and
	// will be collected on restart because its generation no longer exists.
	if err := os.Remove(s.path(e.data)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	os.Remove(s.path(e.sidecar))
	s.used -= e.Size
	delete(s.items, e.id)
	s.lru.Remove(el)
	return nil
}

func (s *Store) makeRoom(size int64) error {
	for s.used > s.limit-s.reserved-size {
		if err := s.remove(s.lru.Back()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) insert(e *entry) error {
	if old := s.items[e.id]; old != nil {
		if err := s.remove(old); err != nil {
			return err
		}
	}
	s.items[e.id] = s.lru.PushFront(e)
	s.used += e.Size
	return nil
}

// Cleanup removes files whose stale fallback window has also elapsed.
func (s *Store) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, el := range s.items {
		if s.expired(el.Value.(*entry), now) {
			s.remove(el)
		}
	}
}

// Stats counts published payload bytes and files, not reservations.
func (s *Store) Stats() (bytes, files int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, int64(len(s.items))
}

// Pending reserves the declared payload size until exactly one Commit or Abort.
// The producer closes File only after all growing-file readers are done.
type Pending struct {
	s    *Store
	id   string
	file *os.File
	size int64
}

func (p *Pending) File() *os.File { return p.file }

func (s *Store) Begin(key string, size int64) (*Pending, error) {
	id := digest(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if size < 0 || size > s.limit-s.reserved {
		return nil, errors.New("invalid size or insufficient cache capacity")
	}
	f, err := os.OpenFile(s.path(id+".part"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := s.makeRoom(size); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	s.reserved += size
	return &Pending{s: s, id: id, file: f, size: size}, nil
}

func (p *Pending) Abort() {
	os.Remove(p.file.Name())
	p.s.mu.Lock()
	p.s.reserved -= p.size
	p.s.mu.Unlock()
}

// Commit publishes a new generation by renaming its sidecar last. The previous
// generation, if still cached, remains usable until this one is complete.
func (p *Pending) Commit(header http.Header) (err error) {
	defer func() {
		if err != nil {
			p.Abort()
		}
	}()
	info, err := p.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != p.size {
		return fmt.Errorf("cache file size %d, expected %d", info.Size(), p.size)
	}
	if err := p.file.Sync(); err != nil {
		return err
	}
	s := p.s
	e := &entry{id: p.id, Meta: Meta{Header: header.Clone(), Size: p.size, Stored: s.now().UTC()}}
	tmp := s.path(p.id + ".tmp")
	if err := writeMeta(tmp, e.Meta); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	order := s.nextOrder()
	e.data = p.id + "." + order + ".data"
	e.sidecar = order + "." + e.data + ".json"
	current, err := os.Lstat(p.file.Name())
	if err != nil || !os.SameFile(current, info) {
		os.Remove(tmp)
		return errInvalidFile
	}
	if err := os.Rename(p.file.Name(), s.path(e.data)); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path(e.sidecar)); err != nil {
		os.Remove(tmp)
		os.Remove(s.path(e.data))
		return err
	}
	if err := s.insert(e); err != nil {
		os.Remove(s.path(e.sidecar))
		os.Remove(s.path(e.data))
		return err
	}
	s.reserved -= p.size
	return nil
}
