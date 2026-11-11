package objstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMemoryBytes is the budget of NewMemory(0).
	DefaultMemoryBytes = 256 << 20
	// memOverhead is charged per object on top of its key and body, so a flood
	// of tiny objects cannot hide under a payload-only count.
	memOverhead = 256
)

type memObj struct {
	data []byte // never modified after it is stored
	info Info
}

// Memory is a RAM-only Store: the test double and the development backend
// (-storage-memory). It is not durable and never touches disk. It has a byte
// budget; a Put that would exceed it fails with KindTooLarge and leaves the
// old object alone.
type Memory struct {
	mu   sync.Mutex
	objs map[string]*memObj
	used int64
	max  int64
	now  func() time.Time
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty store limited to maxBytes (0 means
// DefaultMemoryBytes).
func NewMemory(maxBytes int64) *Memory {
	if maxBytes <= 0 {
		maxBytes = DefaultMemoryBytes
	}
	return &Memory{objs: make(map[string]*memObj), max: maxBytes, now: time.Now}
}

// SetClock replaces the clock used for Modified times (for tests).
func (m *Memory) SetClock(now func() time.Time) {
	m.mu.Lock()
	m.now = now
	m.mu.Unlock()
}

func entryCost(key string, n int) int64 { return int64(n) + int64(len(key)) + memOverhead }

func etagOf(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func (m *Memory) Put(ctx context.Context, key string, data []byte, opts PutOptions) (Info, error) {
	if err := ctxError(ctx); err != nil {
		return Info{}, err
	}
	if err := ValidKey(key); err != nil {
		return Info{}, err
	}
	ct, err := normalizeContentType(opts.ContentType)
	if err != nil {
		return Info{}, err
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	etag := etagOf(cp)

	m.mu.Lock()
	defer m.mu.Unlock()
	info := Info{Size: int64(len(cp)), ContentType: ct, ETag: etag, Modified: m.now().UTC()}
	return info, m.storeLocked(key, &memObj{data: cp, info: info})
}

// storeLocked adds or replaces key, enforcing the budget.
func (m *Memory) storeLocked(key string, o *memObj) error {
	delta := entryCost(key, len(o.data))
	if old := m.objs[key]; old != nil {
		delta -= entryCost(key, len(old.data))
	}
	if m.used+delta > m.max {
		return newError(KindTooLarge, errors.New("memory store is full"))
	}
	m.objs[key] = o
	m.used += delta
	return nil
}

func (m *Memory) Get(ctx context.Context, key string) (*Object, error) {
	if err := ctxError(ctx); err != nil {
		return nil, err
	}
	if err := ValidKey(key); err != nil {
		return nil, err
	}
	m.mu.Lock()
	o := m.objs[key]
	m.mu.Unlock()
	if o == nil {
		return nil, newError(KindNotFound, nil)
	}
	return &Object{Info: o.info, Data: o.data}, nil
}

func (m *Memory) GetIfChanged(ctx context.Context, key, etag string) (*Object, bool, error) {
	obj, err := m.Get(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if etag != "" && etag == obj.ETag {
		return nil, true, nil
	}
	return obj, false, nil
}

func (m *Memory) Head(ctx context.Context, key string) (Info, error) {
	obj, err := m.Get(ctx, key)
	if err != nil {
		return Info{}, err
	}
	return obj.Info, nil
}

func (m *Memory) Delete(ctx context.Context, key string) error {
	if err := ctxError(ctx); err != nil {
		return err
	}
	if err := ValidKey(key); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.objs[key]; old != nil {
		m.used -= entryCost(key, len(old.data))
		delete(m.objs, key)
	}
	return nil
}

func (m *Memory) Copy(ctx context.Context, from, to string) (Info, error) {
	if err := ctxError(ctx); err != nil {
		return Info{}, err
	}
	if err := ValidKey(from); err != nil {
		return Info{}, err
	}
	if err := ValidKey(to); err != nil {
		return Info{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.objs[from]
	if src == nil {
		return Info{}, newError(KindNotFound, nil)
	}
	if from == to {
		return src.info, nil
	}
	// The body is immutable, so both objects can share the slice; the budget
	// still charges both.
	info := src.info
	info.Modified = m.now().UTC()
	return info, m.storeLocked(to, &memObj{data: src.data, info: info})
}

func (m *Memory) List(ctx context.Context, prefix string, opts ListOptions) (ListResult, error) {
	if err := ctxError(ctx); err != nil {
		return ListResult{}, err
	}
	if err := ValidPrefix(prefix); err != nil {
		return ListResult{}, err
	}
	if opts.After != "" {
		if err := ValidKey(opts.After); err != nil {
			return ListResult{}, err
		}
	}
	limit := listLimit(opts.Limit)

	m.mu.Lock()
	keys := make([]string, 0, 16)
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) && k > opts.After {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()

	sort.Strings(keys)
	res := ListResult{}
	if len(keys) > limit {
		res.Keys = keys[:limit]
		res.Next = keys[limit-1]
	} else {
		res.Keys = keys
	}
	return res, nil
}
