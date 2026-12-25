package proxy

import (
	"container/list"
	"context"
	"net/http"
	"sync"
	"time"
)

// Published entries are immutable and shared by API and tag lookups.
type entry struct {
	key    string
	body   []byte
	header http.Header
	stored time.Time
	ttl    time.Duration
	cost   int64
}

type memory struct {
	mu          sync.Mutex
	limit, used int64
	stale       time.Duration
	items       map[string]*list.Element
	lru         list.List
	loading     map[string]chan struct{}
}

func newMemory(limit int64, stale time.Duration) *memory {
	return &memory{limit: limit, stale: stale, items: make(map[string]*list.Element), loading: make(map[string]chan struct{})}
}

func (m *memory) remove(el *list.Element) {
	e := el.Value.(*entry)
	delete(m.items, e.key)
	m.used -= e.cost
	m.lru.Remove(el)
}

func (m *memory) put(e *entry) bool {
	e.cost = int64(len(e.key) + cap(e.body) + 192)
	for k, vv := range e.header {
		e.cost += int64(len(k) + 48)
		for _, v := range vv {
			e.cost += int64(len(v) + 16)
		}
	}
	if e.cost > m.limit {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.items[e.key]; old != nil {
		m.remove(old)
	}
	for m.used > m.limit-e.cost {
		m.remove(m.lru.Back())
	}
	m.items[e.key] = m.lru.PushFront(e)
	m.used += e.cost
	return true
}

func (m *memory) cleanup() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, el := range m.items {
		e := el.Value.(*entry)
		if time.Since(e.stored)-e.ttl >= m.stale {
			m.remove(el)
		}
	}
}

// acquire returns a fresh entry, or the right to load and a possible
// stale fallback. Waiters retry lookup after the leader publishes or exits.
func (m *memory) acquire(ctx context.Context, key string) (*entry, func(), error) {
	for {
		m.mu.Lock()
		var old *entry
		if el := m.items[key]; el != nil {
			e := el.Value.(*entry)
			age := time.Since(e.stored)
			if age < e.ttl {
				m.lru.MoveToFront(el)
				m.mu.Unlock()
				return e, nil, nil
			}
			if age-e.ttl < m.stale {
				old = e
			} else {
				m.remove(el)
			}
		}
		if done := m.loading[key]; done != nil {
			m.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		m.loading[key] = done
		m.mu.Unlock()
		return old, func() {
			m.mu.Lock()
			delete(m.loading, key)
			close(done)
			m.mu.Unlock()
		}, nil
	}
}
