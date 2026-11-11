package appmgr

import (
	"sync"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

func TestBudgetReserveAndRelease(t *testing.T) {
	b := NewBudget(100)
	if b.Limit() != 100 || b.Used() != 0 {
		t.Fatalf("new budget: limit %d used %d", b.Limit(), b.Used())
	}
	if !b.TryReserve(60) || b.Used() != 60 {
		t.Fatal("reserving 60 of 100 should work")
	}
	if b.TryReserve(41) {
		t.Error("reserving 41 more must fail: 60+41 > 100")
	}
	if b.Used() != 60 {
		t.Errorf("a failed reserve changed the count: %d", b.Used())
	}
	if !b.TryReserve(40) || b.Used() != 100 {
		t.Error("reserving exactly the rest should work")
	}
	if b.TryReserve(1) {
		t.Error("a full budget must refuse")
	}
	b.Release(100)
	if b.Used() != 0 {
		t.Errorf("used = %d after releasing everything", b.Used())
	}
}

func TestBudgetEdges(t *testing.T) {
	if b := NewBudget(0); b.Limit() != 1 {
		t.Errorf("a zero limit is raised to 1, got %d", b.Limit())
	}
	b := NewBudget(10)
	if b.TryReserve(-1) {
		t.Error("a negative reservation must be refused")
	}
	if !b.TryReserve(0) {
		t.Error("reserving zero is fine")
	}
	b.Release(5) // more than is reserved: clamped, never negative
	if b.Used() != 0 {
		t.Errorf("used = %d, want 0", b.Used())
	}
	b.Release(-3)
	b.Release(0)
	if b.Used() != 0 {
		t.Errorf("used = %d after odd releases", b.Used())
	}
}

func TestReservationGrowShrinkRelease(t *testing.T) {
	b := NewBudget(100)
	r := &reservation{b: b}
	if !r.grow(30) || b.Used() != 30 {
		t.Fatal("grow to 30")
	}
	if !r.grow(20) || b.Used() != 30 {
		t.Error("growing to less than held must change nothing")
	}
	if !r.grow(80) || b.Used() != 80 {
		t.Error("grow to 80 reserves only the difference")
	}
	if r.grow(101) || b.Used() != 80 || r.held != 80 {
		t.Error("a failed grow must leave the reservation as it was")
	}
	r.shrink(50)
	if b.Used() != 50 || r.held != 50 {
		t.Errorf("shrink: used %d held %d", b.Used(), r.held)
	}
	r.shrink(70) // not a shrink
	r.shrink(-5) // clamps to zero
	if b.Used() != 0 {
		t.Errorf("used = %d after shrinking to <= 0", b.Used())
	}
	r.grow(10)
	r.release()
	r.release() // twice is harmless
	if b.Used() != 0 || r.held != 0 {
		t.Errorf("after release: used %d held %d", b.Used(), r.held)
	}
}

func TestBudgetConcurrentUseNeverExceedsLimit(t *testing.T) {
	const limit = 1000
	b := NewBudget(limit)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if b.TryReserve(37) {
					if u := b.Used(); u > limit {
						t.Errorf("used %d over the limit %d", u, limit)
						return
					}
					b.Release(37)
				}
			}
		}()
	}
	wg.Wait()
	if b.Used() != 0 {
		t.Errorf("used = %d at the end, want 0", b.Used())
	}
}

func TestMultipartBytes(t *testing.T) {
	m := &luaapi.Multipart{
		Fields: map[string]string{"ab": "cde"},                                                                          // (2+3) x 2
		Files:  map[string]*luaapi.Upload{"f": {Filename: "x.txt", ContentType: "text/plain", Data: make([]byte, 100)}}, // 1+100+5+10
	}
	if got, want := multipartBytes(m), int64(10+116); got != want {
		t.Errorf("multipartBytes = %d, want %d", got, want)
	}
}
