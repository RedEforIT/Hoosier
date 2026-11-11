// Package objcache is the bounded in-memory read cache that sits in front of an
// object store (see docs/STORAGE_DESIGN.md).
//
// One Cache holds the whole process's budget (the cache_size setting). Each
// backing store is attached with Wrap, which returns a Store bound to that
// backend and to a freshness time. Layer per-application confinement on top of
// the wrapped store, never below it, so cache keys are the full confined keys
// and one application cannot read another's cached objects.
//
// Semantics:
//   - Reads are served from memory while an entry is younger than the TTL. After
//     that the next read revalidates with GetIfChanged: "not modified" renews the
//     entry, a changed object replaces it, a missing one drops it.
//   - Writes go through to the backing store first; the cache is updated only
//     after the store has acknowledged. This process's own writes, deletes and
//     copies are therefore visible at once. Other processes' changes are seen
//     after the TTL.
//   - Concurrent misses or revalidations of one key share one backend call.
//   - Objects larger than an eighth of the budget are served but not kept.
//
// Nothing here writes to disk.
package objcache

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

// entryOverhead is charged per entry on top of key and body.
const entryOverhead = 256

type entryKey struct {
	backend uint64
	key     string
}

type entry struct {
	key       entryKey
	obj       *objstore.Object
	validated time.Time
	cost      int64
}

// flight is one backend call that several readers wait on.
type flight struct {
	done chan struct{}
	obj  *objstore.Object
	err  error
}

// Cache is the shared byte budget and the entries in it.
type Cache struct {
	mu      sync.Mutex
	max     int64
	used    int64
	lru     *list.List // front = most recently used; values are *entry
	items   map[entryKey]*list.Element
	flights map[entryKey]*flight
	writes  uint64 // bumped by every write; a read that overlapped a write is not stored
	nextID  uint64
	now     func() time.Time
}

// New returns a cache that holds at most maxBytes (body plus key plus a fixed
// overhead per entry). With maxBytes <= 0 the cache is off and Wrap returns
// its argument unchanged.
func New(maxBytes int64) *Cache {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &Cache{
		max:     maxBytes,
		lru:     list.New(),
		items:   make(map[entryKey]*list.Element),
		flights: make(map[entryKey]*flight),
		now:     time.Now,
	}
}

// SetClock replaces the clock (for tests).
func (c *Cache) SetClock(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

// MaxBytes is the budget.
func (c *Cache) MaxBytes() int64 { return c.max }

// Used is the number of bytes currently charged.
func (c *Cache) Used() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// Len is the number of cached objects.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

// Wrap returns inner behind this cache. ttl is how long an entry is served
// without asking inner; 0 means revalidate on every read. The returned Store is
// safe for concurrent use. When the cache is off, inner itself is returned.
func (c *Cache) Wrap(inner objstore.Store, ttl time.Duration) objstore.Store {
	if c.max <= 0 {
		return inner
	}
	if ttl < 0 {
		ttl = 0
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	return &view{c: c, inner: inner, id: id, ttl: ttl}
}

type view struct {
	c     *Cache
	inner objstore.Store
	id    uint64
	ttl   time.Duration
}

var _ objstore.Store = (*view)(nil)

func (v *view) k(key string) entryKey { return entryKey{backend: v.id, key: key} }

func entryCost(key string, n int) int64 { return int64(n) + int64(len(key)) + entryOverhead }

// keepable reports whether an object of n bytes may be cached at all.
func (c *Cache) keepable(n int) bool { return int64(n) <= c.max/8 }

// ---- locked helpers (c.mu held) ----

func (c *Cache) removeLocked(k entryKey) {
	if el, ok := c.items[k]; ok {
		e := el.Value.(*entry)
		c.used -= e.cost
		c.lru.Remove(el)
		delete(c.items, k)
	}
}

func (c *Cache) storeLocked(k entryKey, obj *objstore.Object) {
	if !c.keepable(len(obj.Data)) {
		c.removeLocked(k) // never leave an older version behind
		return
	}
	cost := entryCost(k.key, len(obj.Data))
	if el, ok := c.items[k]; ok {
		e := el.Value.(*entry)
		c.used += cost - e.cost
		e.obj, e.cost, e.validated = obj, cost, c.now()
		c.lru.MoveToFront(el)
	} else {
		c.items[k] = c.lru.PushFront(&entry{key: k, obj: obj, validated: c.now(), cost: cost})
		c.used += cost
	}
	for c.used > c.max && c.lru.Len() > 0 {
		back := c.lru.Back()
		e := back.Value.(*entry)
		c.used -= e.cost
		c.lru.Remove(back)
		delete(c.items, e.key)
	}
}

// ---- reads ----

func (v *view) Get(ctx context.Context, key string) (*objstore.Object, error) {
	if err := objstore.ValidKey(key); err != nil {
		return nil, err
	}
	c, k := v.c, v.k(key)
	for {
		if err := ctx.Err(); err != nil {
			return nil, objstore.FromContext(err)
		}
		c.mu.Lock()
		var stale *objstore.Object
		if el, ok := c.items[k]; ok {
			e := el.Value.(*entry)
			if v.ttl > 0 && c.now().Sub(e.validated) < v.ttl {
				c.lru.MoveToFront(el)
				o := *e.obj
				c.mu.Unlock()
				return &o, nil
			}
			stale = e.obj
		}
		if f, ok := c.flights[k]; ok {
			c.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				return nil, objstore.FromContext(ctx.Err())
			}
			if f.err != nil {
				// The leader's own context ending says nothing about ours.
				if kind := objstore.KindOf(f.err); (kind == objstore.KindCanceled || kind == objstore.KindTimeout) && ctx.Err() == nil {
					continue
				}
				return nil, f.err
			}
			o := *f.obj
			return &o, nil
		}

		f := &flight{done: make(chan struct{})}
		c.flights[k] = f
		start := c.writes
		c.mu.Unlock()

		obj, err := v.load(ctx, key, stale)

		c.mu.Lock()
		delete(c.flights, k)
		f.obj, f.err = obj, err
		if c.writes == start {
			switch {
			case err == nil:
				c.storeLocked(k, obj)
			case errors.Is(err, objstore.ErrNotFound):
				c.removeLocked(k)
			}
		}
		close(f.done)
		c.mu.Unlock()

		if err != nil {
			return nil, err
		}
		o := *obj
		return &o, nil
	}
}

// load asks the backing store, revalidating when there is an older copy.
func (v *view) load(ctx context.Context, key string, stale *objstore.Object) (*objstore.Object, error) {
	if stale == nil {
		return v.inner.Get(ctx, key)
	}
	obj, notModified, err := v.inner.GetIfChanged(ctx, key, stale.ETag)
	if err != nil {
		return nil, err
	}
	if notModified {
		return stale, nil
	}
	return obj, nil
}

func (v *view) GetIfChanged(ctx context.Context, key, etag string) (*objstore.Object, bool, error) {
	obj, err := v.Get(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if etag != "" && etag == obj.ETag {
		return nil, true, nil
	}
	return obj, false, nil
}

func (v *view) Head(ctx context.Context, key string) (objstore.Info, error) {
	if err := objstore.ValidKey(key); err != nil {
		return objstore.Info{}, err
	}
	c, k := v.c, v.k(key)
	c.mu.Lock()
	if el, ok := c.items[k]; ok {
		e := el.Value.(*entry)
		if v.ttl > 0 && c.now().Sub(e.validated) < v.ttl {
			info := e.obj.Info
			c.mu.Unlock()
			return info, nil
		}
	}
	c.mu.Unlock()
	return v.inner.Head(ctx, key)
}

func (v *view) List(ctx context.Context, prefix string, opts objstore.ListOptions) (objstore.ListResult, error) {
	return v.inner.List(ctx, prefix, opts)
}

// ---- writes ----

func (v *view) Put(ctx context.Context, key string, data []byte, opts objstore.PutOptions) (objstore.Info, error) {
	info, err := v.inner.Put(ctx, key, data, opts)
	c, k := v.c, v.k(key)

	var cp []byte
	if err == nil && c.keepable(len(data)) {
		cp = make([]byte, len(data))
		copy(cp, data)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	switch {
	case err != nil:
		// The outcome is unknown (the store may have the new bytes): forget ours.
		c.removeLocked(k)
		return objstore.Info{}, err
	case cp != nil || len(data) == 0:
		c.storeLocked(k, &objstore.Object{Info: info, Data: cp})
	default:
		c.removeLocked(k)
	}
	return info, nil
}

func (v *view) Delete(ctx context.Context, key string) error {
	err := v.inner.Delete(ctx, key)
	c := v.c
	c.mu.Lock()
	c.writes++
	c.removeLocked(v.k(key))
	c.mu.Unlock()
	return err
}

func (v *view) Copy(ctx context.Context, from, to string) (objstore.Info, error) {
	info, err := v.inner.Copy(ctx, from, to)
	c := v.c
	c.mu.Lock()
	c.writes++
	c.removeLocked(v.k(to))
	c.mu.Unlock()
	return info, err
}
