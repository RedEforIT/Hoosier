package session

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

var bg = context.Background()

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newMem(t *testing.T, maxBytes int64, c *clock) *Memory {
	t.Helper()
	m := NewMemory(MemoryOptions{MaxBytes: maxBytes, SweepEvery: -1, Now: c.Now})
	t.Cleanup(m.Close)
	return m
}

func rec(c *clock, data string, ttl time.Duration) Record {
	now := c.Now()
	return Record{Data: []byte(data), Created: now, Expires: now.Add(ttl)}
}

func mustGet(t *testing.T, m *Memory, app, id string) Record {
	t.Helper()
	r, err := m.Get(bg, app, id)
	if err != nil {
		t.Fatalf("Get(%q, %q): %v", app, id, err)
	}
	return r
}

func wantMissing(t *testing.T, m *Memory, app, id string) {
	t.Helper()
	if _, err := m.Get(bg, app, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(%q, %q) = %v, want ErrNotFound", app, id, err)
	}
}

func mustPut(t *testing.T, m *Memory, app, id string, r Record) {
	t.Helper()
	if err := m.Put(bg, app, id, r); err != nil {
		t.Fatalf("Put(%q, %q): %v", app, id, err)
	}
}

// checkInvariants verifies that the byte accounting, the map and the list agree
// and that the budget holds.
func checkInvariants(t *testing.T, m *Memory) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	n := 0
	for el := m.lru.Front(); el != nil; el = el.Next() {
		e := el.Value.(*entry)
		sum += e.size
		n++
		if m.items[e.key] != el {
			t.Fatalf("map entry for a listed element is missing or different")
		}
	}
	if n != len(m.items) {
		t.Fatalf("list has %d entries, map has %d", n, len(m.items))
	}
	if sum != m.used {
		t.Fatalf("sum of entry sizes %d != used %d", sum, m.used)
	}
	if m.used > m.max {
		t.Fatalf("used %d exceeds budget %d", m.used, m.max)
	}
}

func TestMakeKey(t *testing.T) {
	if MakeKey("a", "b") != MakeKey("a", "b") {
		t.Fatal("MakeKey is not deterministic")
	}
	if MakeKey("ab", "c") == MakeKey("a", "bc") {
		t.Fatal("application and id run together")
	}
	if MakeKey("a", "x") == MakeKey("a", "y") {
		t.Fatal("different ids share a key")
	}
	if MakeKey("a", "x") == MakeKey("b", "x") {
		t.Fatal("different applications share a key")
	}
}

func TestPutGetRoundTrip(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	want := rec(c, `{"user_id":7}`, time.Hour)
	mustPut(t, m, "forum", "id1", want)
	got := mustGet(t, m, "forum", "id1")
	if string(got.Data) != `{"user_id":7}` {
		t.Fatalf("data = %q", got.Data)
	}
	if !got.Created.Equal(want.Created) || !got.Expires.Equal(want.Expires) {
		t.Fatalf("times changed: %v %v", got.Created, got.Expires)
	}
	checkInvariants(t, m)
}

func TestNotFoundAndDelete(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	wantMissing(t, m, "forum", "nope")
	mustPut(t, m, "forum", "id1", rec(c, "x", time.Hour))
	if err := m.Delete(bg, "forum", "id1"); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, m, "forum", "id1")
	if err := m.Delete(bg, "forum", "id1"); err != nil {
		t.Fatalf("deleting a missing session: %v", err)
	}
	if m.Len() != 0 || m.Bytes() != 0 {
		t.Fatalf("len %d bytes %d after delete", m.Len(), m.Bytes())
	}
}

func TestDataIsCopied(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	in := []byte("original")
	mustPut(t, m, "a", "id", Record{Data: in, Created: c.Now(), Expires: c.Now().Add(time.Hour)})
	in[0] = 'X'
	got := mustGet(t, m, "a", "id")
	if string(got.Data) != "original" {
		t.Fatalf("store aliased the caller's slice: %q", got.Data)
	}
	got.Data[0] = 'Y'
	again := mustGet(t, m, "a", "id")
	if string(again.Data) != "original" {
		t.Fatalf("store handed out its own slice: %q", again.Data)
	}
}

func TestApplicationsAreSeparate(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "shop", "same-id", rec(c, "shop data", time.Hour))
	wantMissing(t, m, "blog", "same-id")
	mustPut(t, m, "blog", "same-id", rec(c, "blog data", time.Hour))
	if got := mustGet(t, m, "shop", "same-id"); string(got.Data) != "shop data" {
		t.Fatalf("shop sees %q", got.Data)
	}
	if err := m.Delete(bg, "blog", "same-id"); err != nil {
		t.Fatal(err)
	}
	mustGet(t, m, "shop", "same-id")
	if err := m.Touch(bg, "blog", "same-id", c.Now().Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Touch across applications = %v", err)
	}
}

func TestBadKey(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	r := rec(c, "x", time.Hour)
	for _, k := range [][2]string{{"", "id"}, {"app", ""}, {"", ""}} {
		if _, err := m.Get(bg, k[0], k[1]); !errors.Is(err, ErrBadKey) {
			t.Errorf("Get(%q, %q) = %v", k[0], k[1], err)
		}
		if err := m.Put(bg, k[0], k[1], r); !errors.Is(err, ErrBadKey) {
			t.Errorf("Put(%q, %q) = %v", k[0], k[1], err)
		}
		if err := m.Touch(bg, k[0], k[1], r.Expires); !errors.Is(err, ErrBadKey) {
			t.Errorf("Touch(%q, %q) = %v", k[0], k[1], err)
		}
		if err := m.Delete(bg, k[0], k[1]); !errors.Is(err, ErrBadKey) {
			t.Errorf("Delete(%q, %q) = %v", k[0], k[1], err)
		}
	}
	if m.Len() != 0 {
		t.Fatalf("len = %d", m.Len())
	}
}

func TestCanceledContext(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "id", rec(c, "x", time.Hour))
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := m.Get(ctx, "a", "id"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get = %v", err)
	}
	if err := m.Put(ctx, "a", "other", rec(c, "y", time.Hour)); !errors.Is(err, context.Canceled) {
		t.Errorf("Put = %v", err)
	}
	if err := m.Touch(ctx, "a", "id", c.Now().Add(time.Hour)); !errors.Is(err, context.Canceled) {
		t.Errorf("Touch = %v", err)
	}
	if err := m.Delete(ctx, "a", "id"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete = %v", err)
	}
	// Nothing happened: the first session is still there, the second never was.
	mustGet(t, m, "a", "id")
	wantMissing(t, m, "a", "other")
}

func TestExpiry(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "id", rec(c, "x", 10*time.Second))

	c.Advance(10*time.Second - time.Millisecond)
	mustGet(t, m, "a", "id")

	c.Advance(time.Millisecond) // exactly at Expires: gone
	wantMissing(t, m, "a", "id")
	if m.Len() != 0 || m.Bytes() != 0 {
		t.Fatalf("expired entry still charged: len %d bytes %d", m.Len(), m.Bytes())
	}
}

func TestPutAlreadyExpiredStoresNothing(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "id", rec(c, "old", time.Hour))
	mustPut(t, m, "a", "id", rec(c, "new", -time.Second)) // expired on arrival
	wantMissing(t, m, "a", "id")
	mustPut(t, m, "a", "fresh", rec(c, "x", 0)) // expires exactly now
	wantMissing(t, m, "a", "fresh")
	if m.Len() != 0 || m.Bytes() != 0 {
		t.Fatalf("len %d bytes %d", m.Len(), m.Bytes())
	}
}

func TestTouch(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "id", rec(c, "data", 10*time.Second))

	c.Advance(8 * time.Second)
	newExp := c.Now().Add(10 * time.Second)
	if err := m.Touch(bg, "a", "id", newExp); err != nil {
		t.Fatal(err)
	}
	c.Advance(5 * time.Second) // 13 s after creation: would have expired
	got := mustGet(t, m, "a", "id")
	if !got.Expires.Equal(newExp) {
		t.Fatalf("expires = %v, want %v", got.Expires, newExp)
	}
	if string(got.Data) != "data" {
		t.Fatalf("Touch changed the data: %q", got.Data)
	}

	if err := m.Touch(bg, "a", "missing", newExp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Touch of a missing session = %v", err)
	}

	// Touch on a session that has already expired reports not found and removes it.
	c.Advance(time.Hour)
	if err := m.Touch(bg, "a", "id", c.Now().Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Touch of an expired session = %v", err)
	}
	if m.Len() != 0 {
		t.Fatalf("len = %d", m.Len())
	}

	// A Touch to a time that has already passed removes a live session.
	mustPut(t, m, "a", "id2", rec(c, "x", time.Hour))
	if err := m.Touch(bg, "a", "id2", c.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, m, "a", "id2")
	checkInvariants(t, m)
}

func TestTooLarge(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	big := Record{Data: make([]byte, MaxData+1), Created: c.Now(), Expires: c.Now().Add(time.Hour)}
	if err := m.Put(bg, "a", "id", big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over MaxData = %v", err)
	}
	exact := Record{Data: make([]byte, MaxData), Created: c.Now(), Expires: c.Now().Add(time.Hour)}
	mustPut(t, m, "a", "id", exact)

	// A store budget smaller than one entry refuses it, and a refused Put leaves
	// the earlier session alone.
	small := newMem(t, 500, c)
	mustPut(t, small, "a", "id", rec(c, strings.Repeat("x", 200), time.Hour))    // 456
	err := small.Put(bg, "a", "id", rec(c, strings.Repeat("y", 300), time.Hour)) // 556 > 500
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the store budget = %v", err)
	}
	if got := mustGet(t, small, "a", "id"); string(got.Data) != strings.Repeat("x", 200) {
		t.Fatalf("a refused Put changed the stored session")
	}
	checkInvariants(t, small)
}

func TestReplaceKeepsAccounting(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "id", rec(c, strings.Repeat("x", 100), time.Hour))
	mustPut(t, m, "a", "id", rec(c, strings.Repeat("y", 10), time.Hour))
	if m.Len() != 1 {
		t.Fatalf("len = %d", m.Len())
	}
	if want := int64(10 + entryOverhead); m.Bytes() != want {
		t.Fatalf("bytes = %d, want %d", m.Bytes(), want)
	}
	checkInvariants(t, m)
}

func TestLRUEviction(t *testing.T) {
	c := newClock()
	data := strings.Repeat("x", 100)
	per := int64(100 + entryOverhead)
	m := newMem(t, 3*per, c) // room for exactly three

	mustPut(t, m, "a", "1", rec(c, data, time.Hour))
	mustPut(t, m, "a", "2", rec(c, data, time.Hour))
	mustPut(t, m, "a", "3", rec(c, data, time.Hour))
	mustGet(t, m, "a", "1") // 1 is now the most recently used; 2 is the oldest

	mustPut(t, m, "a", "4", rec(c, data, time.Hour))
	wantMissing(t, m, "a", "2")
	mustGet(t, m, "a", "1")
	mustGet(t, m, "a", "3")
	mustGet(t, m, "a", "4")
	if m.Len() != 3 {
		t.Fatalf("len = %d", m.Len())
	}
	checkInvariants(t, m)

	// Touch also counts as a use.
	if err := m.Touch(bg, "a", "1", c.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	mustPut(t, m, "a", "5", rec(c, data, time.Hour)) // evicts the oldest of 3, 4
	wantMissing(t, m, "a", "3")
	mustGet(t, m, "a", "1")
	checkInvariants(t, m)
}

func TestLargeEntryEvictsSeveralSmallOnes(t *testing.T) {
	c := newClock()
	per := int64(100 + entryOverhead)
	m := newMem(t, 4*per, c)
	for i := 0; i < 4; i++ {
		mustPut(t, m, "a", fmt.Sprint(i), rec(c, strings.Repeat("x", 100), time.Hour))
	}
	// One entry that takes up three slots: three old ones must go.
	mustPut(t, m, "a", "big", rec(c, strings.Repeat("y", 3*100+2*entryOverhead), time.Hour))
	if m.Len() != 2 {
		t.Fatalf("len = %d, want the big entry and one small one", m.Len())
	}
	mustGet(t, m, "a", "big")
	mustGet(t, m, "a", "3")
	checkInvariants(t, m)
}

func TestBudgetNeverExceeded(t *testing.T) {
	c := newClock()
	m := newMem(t, 10000, c)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 5000; i++ {
		id := fmt.Sprint(rng.IntN(100))
		mustPut(t, m, "a", id, rec(c, strings.Repeat("z", rng.IntN(2000)), time.Hour))
		checkInvariants(t, m)
	}
}

func TestSweep(t *testing.T) {
	c := newClock()
	m := newMem(t, 0, c)
	mustPut(t, m, "a", "short1", rec(c, "x", time.Minute))
	mustPut(t, m, "a", "long", rec(c, "x", time.Hour))
	mustPut(t, m, "b", "short2", rec(c, "x", 2*time.Minute))

	if n := m.Sweep(); n != 0 {
		t.Fatalf("swept %d before anything expired", n)
	}
	c.Advance(3 * time.Minute)
	if n := m.Sweep(); n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	if m.Len() != 1 {
		t.Fatalf("len = %d", m.Len())
	}
	mustGet(t, m, "a", "long")
	checkInvariants(t, m)
}

func TestBackgroundSweep(t *testing.T) {
	m := NewMemory(MemoryOptions{SweepEvery: 5 * time.Millisecond})
	defer m.Close()
	now := time.Now()
	if err := m.Put(bg, "a", "id", Record{Data: []byte("x"), Created: now, Expires: now.Add(20 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for m.Len() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the background sweep never removed the expired session")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	m := NewMemory(MemoryOptions{SweepEvery: time.Millisecond})
	m.Close()
	m.Close()
	// Still usable, just no longer sweeping.
	now := time.Now()
	if err := m.Put(bg, "a", "id", Record{Data: []byte("x"), Created: now, Expires: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(bg, "a", "id"); err != nil {
		t.Fatal(err)
	}

	quiet := NewMemory(MemoryOptions{SweepEvery: -1})
	quiet.Close()
	quiet.Close()
}

func TestConcurrentUse(t *testing.T) {
	c := newClock()
	m := newMem(t, 20000, c)
	apps := []string{"a", "b", "c"}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(seed, seed+1))
			for i := 0; i < 2000; i++ {
				app := apps[rng.IntN(len(apps))]
				id := fmt.Sprint(rng.IntN(50))
				switch rng.IntN(6) {
				case 0, 1:
					_ = m.Put(bg, app, id, rec(c, strings.Repeat("d", rng.IntN(1500)), time.Duration(1+rng.IntN(60))*time.Second))
				case 2:
					_, _ = m.Get(bg, app, id)
				case 3:
					_ = m.Touch(bg, app, id, c.Now().Add(30*time.Second))
				case 4:
					_ = m.Delete(bg, app, id)
				case 5:
					if rng.IntN(20) == 0 {
						c.Advance(time.Second)
						m.Sweep()
					}
				}
			}
		}(uint64(g) + 1)
	}
	wg.Wait()
	checkInvariants(t, m)
}
