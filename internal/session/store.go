// Package session holds server-side session data for Hoosier applications.
//
// The store never sees a raw session id as a lookup key: every operation takes
// the application's name and the id and hashes the pair (SHA-256, length
// prefixed), so a leaked or dumped store holds no usable ids and an id issued
// to one application means nothing to another.
//
// Expiry is decided by the caller (the session middleware knows the idle and
// absolute timeouts); the store only enforces the Expires time it was given.
package session

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	// MaxData is the largest serialized session payload a store accepts.
	MaxData = 16 << 10
	// DefaultMemory is the default byte budget of the in-memory store.
	DefaultMemory = 64 << 20
	// DefaultSweepEvery is how often the in-memory store drops expired entries.
	DefaultSweepEvery = time.Minute

	// entryOverhead is charged per entry on top of its data, so that many tiny
	// sessions cannot slip under a byte budget that only counts payload.
	entryOverhead = 256
)

var (
	// ErrNotFound means there is no live session for that application and id
	// (never created, deleted, evicted or expired).
	ErrNotFound = errors.New("session: not found")
	// ErrTooLarge means the payload exceeds MaxData or the whole store budget.
	ErrTooLarge = errors.New("session: data too large")
	// ErrBadKey means the application name or the id was empty.
	ErrBadKey = errors.New("session: empty application or id")
)

// Key is what a store indexes sessions by: a hash of application and id.
type Key [sha256.Size]byte

// MakeKey derives the key for an application's session id. The application
// name is length-prefixed so ("ab", "c") and ("a", "bc") cannot collide.
func MakeKey(app, id string) Key {
	h := sha256.New()
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(app)))
	h.Write(n[:])
	h.Write([]byte(app))
	h.Write([]byte(id))
	var k Key
	h.Sum(k[:0])
	return k
}

// Record is one stored session.
type Record struct {
	Data    []byte    // serialized session data (JSON), at most MaxData bytes
	Created time.Time // when the session was first created (absolute timeout)
	Expires time.Time // the session is gone from this instant on
}

// Store is where sessions live. Implementations are safe for concurrent use
// and give up promptly when ctx ends. Every method takes the application name
// and the raw id; the store derives the Key itself.
type Store interface {
	// Get returns a copy of the record, or ErrNotFound.
	Get(ctx context.Context, app, id string) (Record, error)
	// Put stores or replaces the record. A record that has already expired is
	// not stored (and removes any earlier one under that key).
	Put(ctx context.Context, app, id string, r Record) error
	// Touch moves the expiry of an existing session without rewriting its data
	// (the idle timeout). It returns ErrNotFound if there is no live session.
	// An expiry that is already in the past removes the session.
	Touch(ctx context.Context, app, id string, expires time.Time) error
	// Delete removes the session. Deleting one that does not exist is not an
	// error.
	Delete(ctx context.Context, app, id string) error
}

var _ Store = (*Memory)(nil)

// MemoryOptions configures NewMemory. The zero value is usable.
type MemoryOptions struct {
	// MaxBytes is the budget for all entries (data plus a fixed overhead per
	// entry). Zero or negative means DefaultMemory.
	MaxBytes int64
	// SweepEvery is the interval of the background sweep of expired entries.
	// Zero means DefaultSweepEvery; negative disables the background sweep
	// (expired entries are still never returned, and Sweep can be called by hand).
	SweepEvery time.Duration
	// Now supplies the current time. Nil means time.Now; tests inject a clock.
	Now func() time.Time
}

// Memory is a bounded in-memory Store. When the byte budget is exceeded the
// least recently used sessions are evicted first. Sessions do not survive a
// restart.
type Memory struct {
	mu    sync.Mutex
	max   int64
	used  int64
	now   func() time.Time
	items map[Key]*list.Element
	lru   *list.List // front = most recently used

	stop      chan struct{}
	done      chan struct{} // nil when there is no background sweep
	closeOnce sync.Once
}

type entry struct {
	key     Key
	data    []byte
	created time.Time
	expires time.Time
	size    int64
}

// NewMemory creates a store and, unless disabled, starts its background sweep.
// Call Close to stop it.
func NewMemory(o MemoryOptions) *Memory {
	m := &Memory{
		max:   o.MaxBytes,
		now:   o.Now,
		items: make(map[Key]*list.Element),
		lru:   list.New(),
		stop:  make(chan struct{}),
	}
	if m.max <= 0 {
		m.max = DefaultMemory
	}
	if m.now == nil {
		m.now = time.Now
	}
	every := o.SweepEvery
	if every == 0 {
		every = DefaultSweepEvery
	}
	if every > 0 {
		m.done = make(chan struct{})
		go func() {
			defer close(m.done)
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					m.Sweep()
				case <-m.stop:
					return
				}
			}
		}()
	}
	return m
}

// Close stops the background sweep. It is safe to call more than once; the
// store stays usable afterwards (it just no longer sweeps by itself).
func (m *Memory) Close() {
	m.closeOnce.Do(func() {
		close(m.stop)
		if m.done != nil {
			<-m.done
		}
	})
}

func check(ctx context.Context, app, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if app == "" || id == "" {
		return ErrBadKey
	}
	return nil
}

// remove drops one element. The caller holds m.mu.
func (m *Memory) remove(el *list.Element) {
	e := el.Value.(*entry)
	delete(m.items, e.key)
	m.lru.Remove(el)
	m.used -= e.size
}

// evict drops least recently used entries until the budget holds. The entry at
// the front is never dropped here: Put only accepts entries that fit the budget
// on their own, so stopping at the front always leaves the budget satisfied.
func (m *Memory) evict() {
	for m.used > m.max {
		el := m.lru.Back()
		if el == nil || el == m.lru.Front() {
			return
		}
		m.remove(el)
	}
}

// Get implements Store. A successful Get counts as a use for eviction order.
func (m *Memory) Get(ctx context.Context, app, id string) (Record, error) {
	if err := check(ctx, app, id); err != nil {
		return Record{}, err
	}
	k := MakeKey(app, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[k]
	if !ok {
		return Record{}, ErrNotFound
	}
	e := el.Value.(*entry)
	if !m.now().Before(e.expires) {
		m.remove(el)
		return Record{}, ErrNotFound
	}
	m.lru.MoveToFront(el)
	return Record{Data: bytes.Clone(e.data), Created: e.created, Expires: e.expires}, nil
}

// Put implements Store. A payload over MaxData, or one that cannot fit the
// store's budget even alone, is refused with ErrTooLarge and an existing
// session under that key is left as it was.
func (m *Memory) Put(ctx context.Context, app, id string, r Record) error {
	if err := check(ctx, app, id); err != nil {
		return err
	}
	if len(r.Data) > MaxData {
		return ErrTooLarge
	}
	size := int64(len(r.Data)) + entryOverhead
	if size > m.max {
		return ErrTooLarge
	}
	k := MakeKey(app, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.now().Before(r.Expires) {
		if el, ok := m.items[k]; ok {
			m.remove(el)
		}
		return nil
	}
	if el, ok := m.items[k]; ok {
		e := el.Value.(*entry)
		m.used += size - e.size
		e.data = bytes.Clone(r.Data)
		e.created = r.Created
		e.expires = r.Expires
		e.size = size
		m.lru.MoveToFront(el)
	} else {
		e := &entry{key: k, data: bytes.Clone(r.Data), created: r.Created, expires: r.Expires, size: size}
		m.items[k] = m.lru.PushFront(e)
		m.used += size
	}
	m.evict()
	return nil
}

// Touch implements Store.
func (m *Memory) Touch(ctx context.Context, app, id string, expires time.Time) error {
	if err := check(ctx, app, id); err != nil {
		return err
	}
	k := MakeKey(app, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[k]
	if !ok {
		return ErrNotFound
	}
	e := el.Value.(*entry)
	now := m.now()
	if !now.Before(e.expires) {
		m.remove(el)
		return ErrNotFound
	}
	if !now.Before(expires) {
		m.remove(el)
		return nil
	}
	e.expires = expires
	m.lru.MoveToFront(el)
	return nil
}

// Delete implements Store.
func (m *Memory) Delete(ctx context.Context, app, id string) error {
	if err := check(ctx, app, id); err != nil {
		return err
	}
	k := MakeKey(app, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.items[k]; ok {
		m.remove(el)
	}
	return nil
}

// Sweep removes every expired entry and returns how many it removed. It walks
// the whole store under the lock, which at the default budget is a few
// milliseconds at worst, once a minute.
func (m *Memory) Sweep() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	n := 0
	for el := m.lru.Back(); el != nil; {
		prev := el.Prev()
		if !now.Before(el.Value.(*entry).expires) {
			m.remove(el)
			n++
		}
		el = prev
	}
	return n
}

// Len is the number of stored sessions, including expired ones not yet swept.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}

// Bytes is the current charge against the budget.
func (m *Memory) Bytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}
