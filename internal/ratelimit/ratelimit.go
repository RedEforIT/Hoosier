// Package ratelimit is the counter store behind the Lua ratelimit module.
//
// It implements the generic cell rate algorithm (GCRA): one number per key,
// the "theoretical arrival time" tat. With an emission interval T = per/limit,
// an event at time now is allowed when max(tat, now) + T - now <= per, and then
// tat becomes max(tat, now) + T. That is a burst of up to limit events followed
// by a steady rate of limit events per period, with no window bookkeeping. An
// entry whose tat has passed is the same as no entry, so it can be dropped at
// any time.
//
// The store is in memory, sharded, and bounded by a byte budget. Keys are
// hashed together with the application name, the limiter name and the limiter's
// parameters, so memory per entry does not depend on the key, one application
// cannot touch another's counters, and changing a limiter's parameters starts
// it from zero. When a shard is full, expired entries go first and then the
// entries closest to expiry.
package ratelimit

import (
	"container/heap"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Limits and defaults.
const (
	MinLimit     = 1
	MaxLimit     = 1_000_000
	MinPer       = time.Second
	MaxPer       = 24 * time.Hour
	MaxKeyBytes  = 256
	MaxNameBytes = 64

	// EntryCost is what one entry is charged against the byte budget: the entry,
	// its heap slot and its map slot, with some headroom.
	EntryCost = 128

	DefaultMaxBytes   = 16 << 20
	DefaultSweepEvery = time.Minute

	shardCount = 16
)

// ErrInvalid is wrapped by every error that reports a bad argument.
var ErrInvalid = errors.New("ratelimit: invalid argument")

// Limit is "Limit events per Per", with a burst of up to Limit.
type Limit struct {
	Limit int
	Per   time.Duration
}

// Validate reports whether l is within the supported range.
func (l Limit) Validate() error {
	if l.Limit < MinLimit || l.Limit > MaxLimit {
		return fmt.Errorf("%w: limit must be between %d and %d", ErrInvalid, MinLimit, MaxLimit)
	}
	if l.Per < MinPer || l.Per > MaxPer {
		return fmt.Errorf("%w: period must be between %v and %v", ErrInvalid, MinPer, MaxPer)
	}
	return nil
}

// interval is the emission interval T.
func (l Limit) interval() int64 {
	t := int64(l.Per) / int64(l.Limit)
	if t < 1 {
		t = 1
	}
	return t
}

// Config configures a Store. Zero values get defaults.
type Config struct {
	MaxBytes   int              // byte budget for all entries (default 16 MiB)
	Clock      func() time.Time // default time.Now
	SweepEvery time.Duration    // expired-entry sweep interval (default 1 minute); negative disables it
}

// MakeKey derives the store key. The inputs are length-prefixed so that
// ("ab", "c") and ("a", "bc") cannot collide.
func MakeKey(app, name string, l Limit, key string) [16]byte {
	h := sha256.New()
	var n [8]byte
	str := func(s string) {
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	str(app)
	str(name)
	binary.BigEndian.PutUint64(n[:], uint64(l.Limit))
	h.Write(n[:])
	binary.BigEndian.PutUint64(n[:], uint64(l.Per))
	h.Write(n[:])
	str(key)
	var out [16]byte
	copy(out[:], h.Sum(nil))
	return out
}

type entry struct {
	key [16]byte
	tat int64 // theoretical arrival time, nanoseconds
	idx int   // position in the shard's heap
}

// minHeap orders entries by tat, so the one closest to expiry is on top.
type minHeap []*entry

func (h minHeap) Len() int           { return len(h) }
func (h minHeap) Less(i, j int) bool { return h[i].tat < h[j].tat }
func (h minHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idx = i
	h[j].idx = j
}
func (h *minHeap) Push(x any) {
	e := x.(*entry)
	e.idx = len(*h)
	*h = append(*h, e)
}
func (h *minHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	e.idx = -1
	return e
}

type shard struct {
	mu  sync.Mutex
	m   map[[16]byte]*entry
	h   minHeap
	max int // entries this shard may hold
}

// Store holds the counters of every limiter of every application.
type Store struct {
	shards  [shardCount]shard
	clock   func() time.Time
	evicted atomic.Int64

	stop chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// New creates a Store and starts its background sweep.
func New(cfg Config) *Store {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.SweepEvery == 0 {
		cfg.SweepEvery = DefaultSweepEvery
	}
	s := &Store{clock: cfg.Clock, stop: make(chan struct{})}
	per := max(1, cfg.MaxBytes/EntryCost/shardCount)
	for i := range s.shards {
		s.shards[i].m = make(map[[16]byte]*entry)
		s.shards[i].max = per
	}
	if cfg.SweepEvery > 0 {
		s.wg.Add(1)
		go s.sweeper(cfg.SweepEvery)
	}
	return s
}

func (s *Store) sweeper(every time.Duration) {
	defer s.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

// Close stops the background sweep. It is safe to call more than once.
func (s *Store) Close() {
	s.once.Do(func() { close(s.stop) })
	s.wg.Wait()
}

func checkArgs(name string, l Limit, key string) error {
	if name == "" || len(name) > MaxNameBytes {
		return fmt.Errorf("%w: limiter name must be 1 to %d bytes", ErrInvalid, MaxNameBytes)
	}
	if len(key) > MaxKeyBytes {
		return fmt.Errorf("%w: key is longer than %d bytes", ErrInvalid, MaxKeyBytes)
	}
	return l.Validate()
}

// Hit records one event for key and says whether it is allowed. When it is
// not, nothing is recorded (a refused event does not push the allowance
// further away) and retry is how long until an event would be allowed.
func (s *Store) Hit(app, name string, l Limit, key string) (ok bool, retry time.Duration, err error) {
	return s.take(app, name, l, key, true)
}

// Allowed answers the same question as Hit without recording anything.
func (s *Store) Allowed(app, name string, l Limit, key string) (ok bool, retry time.Duration, err error) {
	return s.take(app, name, l, key, false)
}

// Reset forgets key.
func (s *Store) Reset(app, name string, l Limit, key string) error {
	if err := checkArgs(name, l, key); err != nil {
		return err
	}
	k := MakeKey(app, name, l, key)
	sh := &s.shards[k[0]%shardCount]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.m[k]; e != nil {
		heap.Remove(&sh.h, e.idx)
		delete(sh.m, k)
	}
	return nil
}

func (s *Store) take(app, name string, l Limit, key string, charge bool) (bool, time.Duration, error) {
	if err := checkArgs(name, l, key); err != nil {
		return false, 0, err
	}
	k := MakeKey(app, name, l, key)
	now := s.clock().UnixNano()
	per := int64(l.Per)
	t := l.interval()

	sh := &s.shards[k[0]%shardCount]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	e := sh.m[k]
	tat := now
	if e != nil && e.tat > now {
		tat = e.tat
	}
	newTat := tat + t
	if newTat-now > per {
		return false, time.Duration(newTat - per - now), nil
	}
	if !charge {
		return true, 0, nil
	}
	if e != nil {
		e.tat = newTat
		heap.Fix(&sh.h, e.idx)
		return true, 0, nil
	}
	if len(sh.m) >= sh.max {
		s.makeRoom(sh, now)
	}
	e = &entry{key: k, tat: newTat}
	sh.m[k] = e
	heap.Push(&sh.h, e)
	return true, 0, nil
}

// makeRoom frees one slot in a full shard: expired entries first, and if there
// are none, the live entry closest to expiry. The caller holds sh.mu.
func (s *Store) makeRoom(sh *shard, now int64) {
	dropExpired(sh, now)
	if len(sh.m) < sh.max {
		return
	}
	victim := heap.Pop(&sh.h).(*entry)
	delete(sh.m, victim.key)
	s.evicted.Add(1)
}

// dropExpired removes every entry whose tat has passed. The caller holds sh.mu.
func dropExpired(sh *shard, now int64) int {
	n := 0
	for len(sh.h) > 0 && sh.h[0].tat <= now {
		e := heap.Pop(&sh.h).(*entry)
		delete(sh.m, e.key)
		n++
	}
	return n
}

// Sweep removes expired entries from every shard and returns how many it removed.
func (s *Store) Sweep() int {
	now := s.clock().UnixNano()
	total := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		total += dropExpired(sh, now)
		sh.mu.Unlock()
	}
	return total
}

// Len is the number of entries currently held.
func (s *Store) Len() int {
	n := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}

// Bytes is the budget charged for the entries currently held.
func (s *Store) Bytes() int { return s.Len() * EntryCost }

// Evicted counts live entries that were dropped to make room.
func (s *Store) Evicted() int64 { return s.evicted.Load() }
