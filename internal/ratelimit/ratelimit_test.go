package ratelimit

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct{ ns atomic.Int64 }

func newClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixNano())
	return c
}

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

// newStore makes a store with a fake clock and no background sweep.
func newStore(t *testing.T, c *fakeClock, maxBytes int) *Store {
	t.Helper()
	s := New(Config{MaxBytes: maxBytes, Clock: c.Now, SweepEvery: -1})
	t.Cleanup(s.Close)
	return s
}

func hit(t *testing.T, s *Store, l Limit, key string) (bool, time.Duration) {
	t.Helper()
	ok, retry, err := s.Hit("app", "login", l, key)
	if err != nil {
		t.Fatal(err)
	}
	return ok, retry
}

func allowed(t *testing.T, s *Store, l Limit, key string) (bool, time.Duration) {
	t.Helper()
	ok, retry, err := s.Allowed("app", "login", l, key)
	if err != nil {
		t.Fatal(err)
	}
	return ok, retry
}

// Three events per three seconds: emission interval one second.
var lim3 = Limit{Limit: 3, Per: 3 * time.Second}

func TestBurstThenRefusal(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 1; i <= 3; i++ {
		if ok, retry := hit(t, s, lim3, "k"); !ok || retry != 0 {
			t.Fatalf("event %d: ok=%v retry=%v, want allowed", i, ok, retry)
		}
	}
	ok, retry := hit(t, s, lim3, "k")
	if ok {
		t.Fatal("the fourth event in the same instant must be refused")
	}
	if retry != time.Second {
		t.Errorf("retry = %v, want 1s", retry)
	}
}

func TestSteadyRateAfterTheBurst(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		hit(t, s, lim3, "k")
	}
	c.Advance(time.Second)
	if ok, _ := hit(t, s, lim3, "k"); !ok {
		t.Error("one second later one more event must be allowed")
	}
	if ok, retry := hit(t, s, lim3, "k"); ok || retry != time.Second {
		t.Errorf("right after that: ok=%v retry=%v, want refused with 1s", ok, retry)
	}
	c.Advance(500 * time.Millisecond)
	if ok, retry := hit(t, s, lim3, "k"); ok || retry != 500*time.Millisecond {
		t.Errorf("half an interval later: ok=%v retry=%v, want refused with 500ms", ok, retry)
	}
}

func TestFullRecoveryAfterOnePeriod(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		hit(t, s, lim3, "k")
	}
	c.Advance(3 * time.Second)
	for i := 1; i <= 3; i++ {
		if ok, _ := hit(t, s, lim3, "k"); !ok {
			t.Fatalf("event %d after a full period must be allowed", i)
		}
	}
	if ok, _ := hit(t, s, lim3, "k"); ok {
		t.Error("the burst is limit events, not more")
	}
}

func TestAllowedDoesNotCharge(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 100; i++ {
		if ok, _ := allowed(t, s, lim3, "k"); !ok {
			t.Fatal("allowed must stay true while nothing was recorded")
		}
	}
	if s.Len() != 0 {
		t.Errorf("Allowed created %d entries", s.Len())
	}
	for i := 1; i <= 3; i++ {
		if ok, _ := hit(t, s, lim3, "k"); !ok {
			t.Fatalf("event %d must still be allowed after 100 Allowed calls", i)
		}
	}
	if ok, retry := allowed(t, s, lim3, "k"); ok || retry != time.Second {
		t.Errorf("after the burst: ok=%v retry=%v, want refused with 1s", ok, retry)
	}
}

func TestRefusedHitDoesNotExtendTheWait(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		hit(t, s, lim3, "k")
	}
	for i := 0; i < 100; i++ {
		if ok, _ := hit(t, s, lim3, "k"); ok {
			t.Fatal("must stay refused")
		}
	}
	c.Advance(time.Second)
	if ok, _ := hit(t, s, lim3, "k"); !ok {
		t.Error("hammering while refused must not push the next allowed time away")
	}
}

func TestLoginPatternCountsFailuresOnly(t *testing.T) {
	// Five failures per 15 minutes. Checking with Allowed and recording only
	// after a failure means successes never use up the allowance.
	c := newClock()
	s := newStore(t, c, 0)
	l := Limit{Limit: 5, Per: 15 * time.Minute}
	for i := 0; i < 50; i++ { // 50 successful logins
		if ok, _ := allowed(t, s, l, "alice"); !ok {
			t.Fatal("successes must not be limited")
		}
	}
	for i := 0; i < 5; i++ { // five failures
		if ok, _ := allowed(t, s, l, "alice"); !ok {
			t.Fatalf("attempt %d must be possible", i+1)
		}
		hit(t, s, l, "alice")
	}
	ok, retry := allowed(t, s, l, "alice")
	if ok {
		t.Fatal("after five failures the sixth attempt must be refused")
	}
	if retry <= 0 || retry > 3*time.Minute {
		t.Errorf("retry = %v, want one emission interval (3m)", retry)
	}
	if err := s.Reset("app", "login", l, "alice"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := allowed(t, s, l, "alice"); !ok {
		t.Error("a reset (successful login) must clear the failures")
	}
}

func TestResetForgetsOnlyThatKey(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		hit(t, s, lim3, "a")
		hit(t, s, lim3, "b")
	}
	if err := s.Reset("app", "login", lim3, "a"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := hit(t, s, lim3, "a"); !ok {
		t.Error("a was reset")
	}
	if ok, _ := hit(t, s, lim3, "b"); ok {
		t.Error("b must be unaffected")
	}
	if err := s.Reset("app", "login", lim3, "never-seen"); err != nil {
		t.Errorf("resetting an unknown key: %v", err)
	}
	if s.Len() != 2 {
		t.Errorf("Len = %d, want 2 (a and b)", s.Len())
	}
}

func TestKeysApplicationsLimitersAndLimitsAreSeparate(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		if ok, _, _ := s.Hit("app", "login", lim3, "k"); !ok {
			t.Fatal("setup")
		}
	}
	if ok, _, _ := s.Hit("app", "login", lim3, "k"); ok {
		t.Fatal("setup: must be exhausted")
	}
	if ok, _, _ := s.Hit("app", "login", lim3, "other"); !ok {
		t.Error("another key shares the counter")
	}
	if ok, _, _ := s.Hit("other-app", "login", lim3, "k"); !ok {
		t.Error("another application shares the counter")
	}
	if ok, _, _ := s.Hit("app", "signup", lim3, "k"); !ok {
		t.Error("another limiter shares the counter")
	}
	changed := Limit{Limit: 4, Per: 3 * time.Second}
	if ok, _, _ := s.Hit("app", "login", changed, "k"); !ok {
		t.Error("changing the parameters must start from zero")
	}
}

func TestMakeKeyIsUnambiguous(t *testing.T) {
	l := lim3
	if MakeKey("ab", "c", l, "k") == MakeKey("a", "bc", l, "k") {
		t.Error("application and limiter names run together")
	}
	if MakeKey("a", "b", l, "ck") == MakeKey("a", "bc", l, "k") {
		t.Error("limiter name and key run together")
	}
	if MakeKey("a", "b", l, "k") != MakeKey("a", "b", l, "k") {
		t.Error("the key must be deterministic")
	}
}

func TestInvalidArguments(t *testing.T) {
	s := newStore(t, newClock(), 0)
	good := Limit{Limit: 5, Per: time.Minute}
	cases := []struct {
		name  string
		lim   Limit
		limit string
		key   string
	}{
		{"zero limit", Limit{Limit: 0, Per: time.Minute}, "login", "k"},
		{"negative limit", Limit{Limit: -1, Per: time.Minute}, "login", "k"},
		{"limit too large", Limit{Limit: MaxLimit + 1, Per: time.Minute}, "login", "k"},
		{"period under a second", Limit{Limit: 5, Per: 500 * time.Millisecond}, "login", "k"},
		{"period over a day", Limit{Limit: 5, Per: 25 * time.Hour}, "login", "k"},
		{"empty limiter name", good, "", "k"},
		{"long limiter name", good, strings.Repeat("n", MaxNameBytes+1), "k"},
		{"long key", good, "login", strings.Repeat("k", MaxKeyBytes+1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for opName, op := range map[string]func() error{
				"Hit":     func() error { _, _, err := s.Hit("app", c.limit, c.lim, c.key); return err },
				"Allowed": func() error { _, _, err := s.Allowed("app", c.limit, c.lim, c.key); return err },
				"Reset":   func() error { return s.Reset("app", c.limit, c.lim, c.key) },
			} {
				if err := op(); !errors.Is(err, ErrInvalid) {
					t.Errorf("%s: error = %v, want ErrInvalid", opName, err)
				}
			}
		})
	}
	if s.Len() != 0 {
		t.Errorf("invalid calls created %d entries", s.Len())
	}
	// The largest key and the edges of the ranges are fine.
	edges := []Limit{{MinLimit, MinPer}, {MaxLimit, MaxPer}}
	for _, l := range edges {
		if _, _, err := s.Hit("app", "login", l, strings.Repeat("k", MaxKeyBytes)); err != nil {
			t.Errorf("limit %+v: %v", l, err)
		}
	}
}

func TestExtremeLimitsStillWork(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	l := Limit{Limit: MaxLimit, Per: time.Second} // interval of 1 microsecond
	for i := 0; i < 10; i++ {
		if ok, _ := hit(t, s, l, "k"); !ok {
			t.Fatalf("event %d refused under a huge limit", i)
		}
	}
	one := Limit{Limit: 1, Per: MaxPer}
	if ok, _ := hit(t, s, one, "k"); !ok {
		t.Fatal("first event of 1 per day")
	}
	if ok, retry := hit(t, s, one, "k"); ok || retry != MaxPer {
		t.Errorf("second: ok=%v retry=%v, want refused with 24h", ok, retry)
	}
}

func TestExpiredEntriesAreSwept(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 20; i++ {
		hit(t, s, lim3, fmt.Sprint("k", i))
	}
	if s.Len() != 20 {
		t.Fatalf("Len = %d, want 20", s.Len())
	}
	if n := s.Sweep(); n != 0 {
		t.Errorf("Sweep removed %d live entries", n)
	}
	c.Advance(10 * time.Second)
	if n := s.Sweep(); n != 20 {
		t.Errorf("Sweep removed %d, want 20", n)
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d after the sweep", s.Len())
	}
}

func TestExpiredEntryIsTheSameAsNoEntry(t *testing.T) {
	c := newClock()
	s := newStore(t, c, 0)
	for i := 0; i < 3; i++ {
		hit(t, s, lim3, "k")
	}
	c.Advance(time.Hour) // never swept
	for i := 1; i <= 3; i++ {
		if ok, _ := hit(t, s, lim3, "k"); !ok {
			t.Fatalf("event %d on an expired but unswept entry must be allowed", i)
		}
	}
	if s.Len() != 1 {
		t.Errorf("Len = %d, want the one entry reused", s.Len())
	}
}

// keysInShardZero returns n keys that land in shard 0, so a test can fill one
// shard and watch what it evicts.
func keysInShardZero(l Limit, n int) []string {
	var out []string
	for i := 0; len(out) < n; i++ {
		k := fmt.Sprint("key", i)
		if MakeKey("app", "login", l, k)[0]%shardCount == 0 {
			out = append(out, k)
		}
	}
	return out
}

func inShardZero(s *Store, l Limit, key string) bool {
	sh := &s.shards[0]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	_, ok := sh.m[MakeKey("app", "login", l, key)]
	return ok
}

func TestByteBudgetIsNeverExceeded(t *testing.T) {
	c := newClock()
	budget := EntryCost * shardCount * 4 // four entries per shard
	s := newStore(t, c, budget)
	l := Limit{Limit: 1, Per: time.Hour}
	for i := 0; i < 5000; i++ {
		hit(t, s, l, fmt.Sprint("k", i))
		c.Advance(time.Millisecond)
		if s.Bytes() > budget {
			t.Fatalf("after %d keys the store holds %d bytes, budget %d", i+1, s.Bytes(), budget)
		}
	}
	if s.Evicted() == 0 {
		t.Error("5000 live keys in a 64-entry store must have evicted something")
	}
}

func TestEvictsTheEntryClosestToExpiry(t *testing.T) {
	c := newClock()
	s := newStore(t, c, EntryCost*shardCount*3) // three entries per shard
	l := Limit{Limit: 1, Per: time.Hour}
	keys := keysInShardZero(l, 4)
	for _, k := range keys[:3] {
		hit(t, s, l, k)
		c.Advance(time.Second) // later keys expire later
	}
	hit(t, s, l, keys[3])
	if inShardZero(s, l, keys[0]) {
		t.Error("the oldest entry should have been evicted")
	}
	for _, k := range keys[1:] {
		if !inShardZero(s, l, k) {
			t.Errorf("%s should have been kept", k)
		}
	}
	if s.Evicted() != 1 {
		t.Errorf("Evicted = %d, want 1", s.Evicted())
	}
}

func TestFullShardDropsExpiredEntriesBeforeEvictingLiveOnes(t *testing.T) {
	c := newClock()
	s := newStore(t, c, EntryCost*shardCount*3)
	l := Limit{Limit: 1, Per: time.Second}
	keys := keysInShardZero(l, 4)
	for _, k := range keys[:3] {
		hit(t, s, l, k)
	}
	c.Advance(5 * time.Second) // all three expired, none swept
	hit(t, s, l, keys[3])
	if s.Evicted() != 0 {
		t.Errorf("Evicted = %d: expired entries should have made the room", s.Evicted())
	}
	if !inShardZero(s, l, keys[3]) || inShardZero(s, l, keys[0]) {
		t.Error("the new entry should be present and the expired ones gone")
	}
}

func TestConcurrentHitsNeverExceedTheLimit(t *testing.T) {
	c := newClock() // frozen: no time passes, so exactly Limit events fit
	s := newStore(t, c, 0)
	l := Limit{Limit: 100, Per: time.Hour}
	var allowedCount atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				ok, _, err := s.Hit("app", "login", l, "shared")
				if err != nil {
					t.Error(err)
					return
				}
				if ok {
					allowedCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := allowedCount.Load(); got != 100 {
		t.Errorf("allowed %d events, want exactly 100 of 800 attempts", got)
	}
}

func TestConcurrentMixedUseUnderRace(t *testing.T) {
	c := newClock()
	s := newStore(t, c, EntryCost*shardCount*8)
	l := Limit{Limit: 5, Per: time.Minute}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := fmt.Sprint("k", (g*500+i)%300)
				switch i % 5 {
				case 0, 1, 2:
					s.Hit("app", "login", l, key)
				case 3:
					s.Allowed("app", "login", l, key)
				default:
					s.Reset("app", "login", l, key)
				}
				if i%100 == 0 {
					c.Advance(time.Second)
					s.Sweep()
				}
			}
		}(g)
	}
	wg.Wait()
	if s.Bytes() > EntryCost*shardCount*8 {
		t.Errorf("store holds %d bytes over a budget of %d", s.Bytes(), EntryCost*shardCount*8)
	}
	// The heap and the map of every shard must agree.
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		if len(sh.h) != len(sh.m) {
			t.Errorf("shard %d: heap has %d entries, map has %d", i, len(sh.h), len(sh.m))
		}
		for j, e := range sh.h {
			if e.idx != j || sh.m[e.key] != e {
				t.Errorf("shard %d: entry %d is inconsistent", i, j)
				break
			}
		}
		sh.mu.Unlock()
	}
}

func TestBackgroundSweepRemovesExpiredEntries(t *testing.T) {
	c := newClock()
	s := New(Config{Clock: c.Now, SweepEvery: 5 * time.Millisecond})
	t.Cleanup(s.Close)
	for i := 0; i < 10; i++ {
		hit(t, s, lim3, fmt.Sprint("k", i))
	}
	c.Advance(time.Hour)
	deadline := time.Now().Add(2 * time.Second)
	for s.Len() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the background sweep left %d entries", s.Len())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	s := New(Config{SweepEvery: time.Millisecond})
	s.Close()
	s.Close()
	// The store still answers after Close; only the sweep has stopped.
	if _, _, err := s.Hit("app", "login", lim3, "k"); err != nil {
		t.Error(err)
	}
}
