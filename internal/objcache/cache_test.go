package objcache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

var bg = context.Background()

// counting wraps a store, counts the calls that reach it, and can hold Get
// calls at a gate.
type counting struct {
	objstore.Store
	gets, ifChanged, heads atomic.Int64
	gate                   chan struct{} // when non-nil, Get blocks until it is closed or ctx ends
	entered                chan struct{} // gets a token each time Get enters (non-blocking)
	readFirst              bool          // with a gate: read the object before waiting, so the reader holds data that can go stale
}

func (c *counting) Get(ctx context.Context, key string) (*objstore.Object, error) {
	c.gets.Add(1)
	if c.gate == nil {
		return c.Store.Get(ctx, key)
	}
	var obj *objstore.Object
	var err error
	if c.readFirst {
		obj, err = c.Store.Get(ctx, key)
	}
	select {
	case c.entered <- struct{}{}:
	default:
	}
	select {
	case <-c.gate:
	case <-ctx.Done():
		return nil, objstore.FromContext(ctx.Err())
	}
	if c.readFirst {
		return obj, err
	}
	return c.Store.Get(ctx, key)
}

func (c *counting) GetIfChanged(ctx context.Context, key, etag string) (*objstore.Object, bool, error) {
	c.ifChanged.Add(1)
	return c.Store.GetIfChanged(ctx, key, etag)
}

func (c *counting) Head(ctx context.Context, key string) (objstore.Info, error) {
	c.heads.Add(1)
	return c.Store.Head(ctx, key)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

type env struct {
	cache *Cache
	back  *counting // the backing store, with call counters
	mem   *objstore.Memory
	view  objstore.Store
	clock *fakeClock
}

func newEnv(t *testing.T, max int64, ttl time.Duration) *env {
	t.Helper()
	mem := objstore.NewMemory(0)
	back := &counting{Store: mem, entered: make(chan struct{}, 64)}
	clock := &fakeClock{t: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
	c := New(max)
	c.SetClock(clock.Now)
	return &env{cache: c, back: back, mem: mem, view: c.Wrap(back, ttl), clock: clock}
}

func seed(t *testing.T, s objstore.Store, key, body string) {
	t.Helper()
	if _, err := s.Put(bg, key, []byte(body), objstore.PutOptions{}); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func mustGet(t *testing.T, s objstore.Store, key string) string {
	t.Helper()
	obj, err := s.Get(bg, key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return string(obj.Data)
}

func TestHitWithinTTL(t *testing.T) {
	e := newEnv(t, 1<<20, 30*time.Second)
	seed(t, e.mem, "k", "v1")
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatal(got)
	}
	e.clock.Advance(29 * time.Second)
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatal(got)
	}
	if e.back.gets.Load() != 1 || e.back.ifChanged.Load() != 0 {
		t.Fatalf("backend calls: gets %d, revalidations %d; want 1 and 0", e.back.gets.Load(), e.back.ifChanged.Load())
	}
}

func TestRevalidateAfterTTLNotModified(t *testing.T) {
	e := newEnv(t, 1<<20, 30*time.Second)
	seed(t, e.mem, "k", "v1")
	mustGet(t, e.view, "k")
	e.clock.Advance(31 * time.Second)
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatal(got)
	}
	if e.back.gets.Load() != 1 || e.back.ifChanged.Load() != 1 {
		t.Fatalf("gets %d, revalidations %d; want 1 and 1", e.back.gets.Load(), e.back.ifChanged.Load())
	}
	// The revalidation renewed the entry: no further call inside the new TTL.
	e.clock.Advance(10 * time.Second)
	mustGet(t, e.view, "k")
	if e.back.ifChanged.Load() != 1 {
		t.Fatal("entry was not renewed by a not-modified answer")
	}
}

func TestRevalidateFindsChange(t *testing.T) {
	e := newEnv(t, 1<<20, 30*time.Second)
	seed(t, e.mem, "k", "v1")
	mustGet(t, e.view, "k")
	seed(t, e.mem, "k", "v2") // another instance wrote it
	// Inside the TTL the old bytes are served: this is the documented bound.
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatalf("inside TTL got %q", got)
	}
	e.clock.Advance(31 * time.Second)
	if got := mustGet(t, e.view, "k"); got != "v2" {
		t.Fatalf("after TTL got %q", got)
	}
	if got := mustGet(t, e.view, "k"); got != "v2" {
		t.Fatalf("second read got %q", got)
	}
}

func TestDeletedElsewhereDisappearsAfterTTL(t *testing.T) {
	e := newEnv(t, 1<<20, 30*time.Second)
	seed(t, e.mem, "k", "v1")
	mustGet(t, e.view, "k")
	if err := e.mem.Delete(bg, "k"); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatalf("inside TTL got %q", got)
	}
	e.clock.Advance(31 * time.Second)
	if _, err := e.view.Get(bg, "k"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("after TTL err = %v", err)
	}
	if e.cache.Len() != 0 || e.cache.Used() != 0 {
		t.Fatalf("entry kept after not found: len %d used %d", e.cache.Len(), e.cache.Used())
	}
}

func TestZeroTTLAlwaysRevalidates(t *testing.T) {
	e := newEnv(t, 1<<20, 0)
	seed(t, e.mem, "k", "v1")
	for i := 0; i < 3; i++ {
		mustGet(t, e.view, "k")
	}
	if e.back.gets.Load() != 1 || e.back.ifChanged.Load() != 2 {
		t.Fatalf("gets %d, revalidations %d; want 1 and 2", e.back.gets.Load(), e.back.ifChanged.Load())
	}
	seed(t, e.mem, "k", "v2")
	if got := mustGet(t, e.view, "k"); got != "v2" {
		t.Fatalf("got %q; ttl 0 must see changes at once", got)
	}
}

func TestOwnWritesAreExact(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	if _, err := e.view.Put(bg, "k", []byte("v1"), objstore.PutOptions{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, e.view, "k"); got != "v1" || e.back.gets.Load() != 0 {
		t.Fatalf("read after put: %q with %d backend gets; a write must fill the cache", got, e.back.gets.Load())
	}
	if _, err := e.view.Put(bg, "k", []byte("v2"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, e.view, "k"); got != "v2" {
		t.Fatalf("overwrite not visible: %q", got)
	}
	if _, err := e.view.Copy(bg, "k", "k2"); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, e.view, "k2"); got != "v2" {
		t.Fatalf("copy = %q", got)
	}
	// Overwrite the copy's destination behind the cache's back, then copy again:
	// the destination entry must be dropped, not left stale.
	seed(t, e.view, "other", "o1")
	if _, err := e.view.Copy(bg, "other", "k2"); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, e.view, "k2"); got != "o1" {
		t.Fatalf("copy over a cached key = %q", got)
	}
	if err := e.view.Delete(bg, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.view.Get(bg, "k"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("read after delete = %v; a delete must be visible at once", err)
	}
}

func TestPutStoresACopy(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	buf := []byte("original")
	if _, err := e.view.Put(bg, "k", buf, objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	copy(buf, "XXXXXXXX")
	if got := mustGet(t, e.view, "k"); got != "original" {
		t.Fatalf("cache shares the caller's buffer: %q", got)
	}
}

func TestFailedPutDropsEntry(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.view, "k", "v1")
	canceled, cancel := context.WithCancel(bg)
	cancel()
	if _, err := e.view.Put(canceled, "k", []byte("v2"), objstore.PutOptions{}); err == nil {
		t.Fatal("put with a canceled context succeeded")
	}
	if e.cache.Len() != 0 {
		t.Fatal("entry kept after a failed write of unknown outcome")
	}
	if got := mustGet(t, e.view, "k"); got != "v1" {
		t.Fatalf("got %q", got)
	}
}

func TestNotFoundIsNotCached(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	for i := 0; i < 2; i++ {
		if _, err := e.view.Get(bg, "missing"); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatal(err)
		}
	}
	if e.back.gets.Load() != 2 {
		t.Fatalf("backend gets = %d, want 2", e.back.gets.Load())
	}
	seed(t, e.mem, "missing", "now here")
	if got := mustGet(t, e.view, "missing"); got != "now here" {
		t.Fatal(got)
	}
}

func TestEvictionByBytesIsLRU(t *testing.T) {
	// Budget 16000: an object may be at most 2000 bytes; 1500-byte bodies cost
	// 1500 + 2 + 256 = 1758, so nine fit and a tenth evicts one.
	e := newEnv(t, 16000, time.Hour)
	body := strings.Repeat("x", 1500)
	for i := 0; i < 10; i++ {
		seed(t, e.mem, fmt.Sprintf("k%d", i), body)
	}
	for i := 0; i < 9; i++ {
		mustGet(t, e.view, fmt.Sprintf("k%d", i))
	}
	if e.cache.Len() != 9 {
		t.Fatalf("len = %d, want 9", e.cache.Len())
	}
	mustGet(t, e.view, "k0") // touch: k1 is now the least recently used
	mustGet(t, e.view, "k9") // evicts k1
	if e.cache.Used() > e.cache.MaxBytes() {
		t.Fatalf("used %d exceeds the budget %d", e.cache.Used(), e.cache.MaxBytes())
	}
	before := e.back.gets.Load()
	mustGet(t, e.view, "k0")
	if e.back.gets.Load() != before {
		t.Error("k0 was evicted although it was just used")
	}
	mustGet(t, e.view, "k1")
	if e.back.gets.Load() != before+1 {
		t.Error("k1 should have been evicted")
	}
}

func TestOversizeObjectIsServedNotKept(t *testing.T) {
	e := newEnv(t, 16000, time.Hour) // limit per object: 2000 bytes
	seed(t, e.mem, "big", strings.Repeat("y", 3000))
	seed(t, e.mem, "small", "ok")
	mustGet(t, e.view, "small")
	for i := 0; i < 2; i++ {
		if got := mustGet(t, e.view, "big"); len(got) != 3000 {
			t.Fatalf("len = %d", len(got))
		}
	}
	if e.back.gets.Load() != 3 {
		t.Fatalf("backend gets = %d, want 3 (small once, big twice)", e.back.gets.Load())
	}
	if e.cache.Len() != 1 {
		t.Fatalf("len = %d: the big object must not flush the small one", e.cache.Len())
	}
	// A write of a big object must also clear a cached older small version.
	if _, err := e.view.Put(bg, "small", []byte(strings.Repeat("z", 3000)), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if e.cache.Len() != 0 {
		t.Fatal("a stale small version survived a big overwrite")
	}
	if got := mustGet(t, e.view, "small"); len(got) != 3000 {
		t.Fatalf("read after big overwrite: len %d", len(got))
	}
}

func TestSingleFlight(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "v1")
	e.back.gate = make(chan struct{})

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := mustGetNoFatal(e.view, "k"); got != "v1" {
				t.Errorf("got %q", got)
			}
		}()
	}
	<-e.back.entered
	time.Sleep(50 * time.Millisecond) // let the others reach the flight
	close(e.back.gate)
	wg.Wait()
	if g := e.back.gets.Load(); g != 1 {
		t.Fatalf("backend gets = %d for %d readers, want 1", g, n)
	}
}

func mustGetNoFatal(s objstore.Store, key string) string {
	obj, err := s.Get(bg, key)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(obj.Data)
}

func TestLeaderCancelDoesNotFailFollowers(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "v1")
	e.back.gate = make(chan struct{})

	leaderCtx, cancel := context.WithCancel(bg)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := e.view.Get(leaderCtx, "k")
		leaderErr <- err
	}()
	<-e.back.entered

	followerGot := make(chan string, 1)
	go func() { followerGot <- mustGetNoFatal(e.view, "k") }()
	time.Sleep(30 * time.Millisecond)

	cancel()
	if err := <-leaderErr; objstore.KindOf(err) != objstore.KindCanceled {
		t.Fatalf("leader err = %v, want canceled", err)
	}
	close(e.back.gate) // lets the follower's own backend call finish
	select {
	case got := <-followerGot:
		if got != "v1" {
			t.Fatalf("follower got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower did not finish")
	}
}

func TestWaiterLeavesWhenItsContextEnds(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "v1")
	e.back.gate = make(chan struct{})
	defer close(e.back.gate)

	go e.view.Get(bg, "k") //nolint:errcheck // leader, held at the gate
	<-e.back.entered

	ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	_, err := e.view.Get(ctx, "k")
	if objstore.KindOf(err) != objstore.KindTimeout {
		t.Fatalf("err = %v, want timeout", err)
	}
}

func TestReadOverlappingAWriteIsNotStored(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "old")
	e.back.gate = make(chan struct{})
	e.back.readFirst = true // the reader reads "old" now and returns it only when released

	done := make(chan string, 1)
	go func() { done <- mustGetNoFatal(e.view, "k") }()
	<-e.back.entered // the reader has started and is holding "old"

	if _, err := e.view.Put(bg, "k", []byte("new"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	close(e.back.gate)
	if got := <-done; got != "old" {
		t.Fatalf("reader returned %q; it read before the write and should hold the old bytes", got)
	}

	if got := mustGet(t, e.view, "k"); got != "new" {
		t.Fatalf("after the write the cache served %q; the overlapping read stored stale bytes", got)
	}
}

func TestBackendsDoNotShareKeys(t *testing.T) {
	c := New(1 << 20)
	m1, m2 := objstore.NewMemory(0), objstore.NewMemory(0)
	seed(t, m1, "k", "one")
	seed(t, m2, "k", "two")
	v1, v2 := c.Wrap(m1, time.Hour), c.Wrap(m2, time.Hour)
	if mustGet(t, v1, "k") != "one" || mustGet(t, v2, "k") != "two" {
		t.Fatal("two backends share cache entries")
	}
	if mustGet(t, v1, "k") != "one" {
		t.Fatal("second read of the first backend")
	}
}

func TestConfinementStaysIntactOverTheCache(t *testing.T) {
	c := New(1 << 20)
	view := c.Wrap(objstore.NewMemory(0), time.Hour)
	a, _ := objstore.Confined(view, "apps/a/")
	b, _ := objstore.Confined(view, "apps/b/")
	seed(t, a, "secret", "for a only")
	mustGet(t, a, "secret") // cached
	if _, err := b.Get(bg, "secret"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("b read a's cached object: %v", err)
	}
	if _, err := a.Get(bg, "../b/x"); !errors.Is(err, objstore.ErrInvalid) {
		t.Fatalf("escape = %v", err)
	}
}

func TestHeadUsesFreshEntry(t *testing.T) {
	e := newEnv(t, 1<<20, 30*time.Second)
	seed(t, e.mem, "k", "v1")
	mustGet(t, e.view, "k")
	info, err := e.view.Head(bg, "k")
	if err != nil || info.Size != 2 || e.back.heads.Load() != 0 {
		t.Fatalf("Head = %+v, %v, backend heads %d", info, err, e.back.heads.Load())
	}
	e.clock.Advance(time.Minute)
	if _, err := e.view.Head(bg, "k"); err != nil || e.back.heads.Load() != 1 {
		t.Fatalf("stale entry must go to the backend: %v, heads %d", err, e.back.heads.Load())
	}
	if _, err := e.view.Head(bg, "missing"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

func TestGetIfChangedThroughTheCache(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "v1")
	obj := mustObj(t, e.view, "k")
	got, notModified, err := e.view.GetIfChanged(bg, "k", obj.ETag)
	if err != nil || got != nil || !notModified {
		t.Fatalf("matching etag: %v %v %v", got, notModified, err)
	}
	got, notModified, err = e.view.GetIfChanged(bg, "k", `"other"`)
	if err != nil || notModified || got == nil || string(got.Data) != "v1" {
		t.Fatalf("other etag: %v %v %v", got, notModified, err)
	}
}

func mustObj(t *testing.T, s objstore.Store, key string) *objstore.Object {
	t.Helper()
	obj, err := s.Get(bg, key)
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestInvalidKeyNeverReachesTheBackend(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	for _, key := range []string{"", "../x", "a//b"} {
		if _, err := e.view.Get(bg, key); !errors.Is(err, objstore.ErrInvalid) {
			t.Errorf("Get(%q) = %v", key, err)
		}
		if _, err := e.view.Head(bg, key); !errors.Is(err, objstore.ErrInvalid) {
			t.Errorf("Head(%q) = %v", key, err)
		}
	}
	if e.back.gets.Load() != 0 || e.back.heads.Load() != 0 {
		t.Fatal("an invalid key reached the backend")
	}
}

func TestCacheOffReturnsTheStoreItself(t *testing.T) {
	mem := objstore.NewMemory(0)
	for _, max := range []int64{0, -5} {
		c := New(max)
		if got := c.Wrap(mem, time.Hour); got != objstore.Store(mem) {
			t.Fatalf("max %d: Wrap did not return the store unchanged", max)
		}
	}
}

func TestReturnedObjectsCannotCorruptTheEntry(t *testing.T) {
	e := newEnv(t, 1<<20, time.Hour)
	seed(t, e.mem, "k", "v1")
	obj := mustObj(t, e.view, "k")
	obj.ContentType = "text/html"
	obj.Size = 9999
	again := mustObj(t, e.view, "k")
	if again.ContentType == "text/html" || again.Size != 2 {
		t.Fatalf("a caller changed the cached metadata: %+v", again.Info)
	}
}

func TestConcurrentUseKeepsAccounting(t *testing.T) {
	e := newEnv(t, 40000, 5*time.Millisecond)
	e.cache.SetClock(time.Now) // real time so entries really expire
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				key := fmt.Sprintf("k%d", i%15)
				switch i % 5 {
				case 0:
					_, _ = e.view.Put(bg, key, []byte(strings.Repeat("a", (i%7)*400)), objstore.PutOptions{})
				case 1:
					_ = e.view.Delete(bg, key)
				case 2:
					_, _ = e.view.Copy(bg, key, fmt.Sprintf("k%d", (i+g)%15))
				default:
					_, _ = e.view.Get(bg, key)
				}
			}
		}(g)
	}
	wg.Wait()

	c := e.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	var sum int64
	for _, el := range c.items {
		sum += el.Value.(*entry).cost
	}
	if sum != c.used {
		t.Fatalf("accounting drifted: entries sum %d, used %d", sum, c.used)
	}
	if c.used > c.max {
		t.Fatalf("used %d exceeds the budget %d", c.used, c.max)
	}
	if c.lru.Len() != len(c.items) {
		t.Fatalf("lru has %d elements, map has %d", c.lru.Len(), len(c.items))
	}
	if len(c.flights) != 0 {
		t.Fatalf("%d flights left behind", len(c.flights))
	}
	// Every cached object must equal what the store holds right now only if it is
	// still inside its TTL; at least the bytes must be internally consistent.
	for _, el := range c.items {
		e := el.Value.(*entry)
		if int64(len(e.obj.Data)) != e.obj.Size {
			t.Fatalf("cached object %q: size %d but %d bytes", e.key.key, e.obj.Size, len(e.obj.Data))
		}
	}
}
