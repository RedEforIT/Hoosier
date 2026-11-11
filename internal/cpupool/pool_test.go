package cpupool

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlots(t *testing.T) {
	tests := []struct{ cores, budget, job, want int }{
		{8, 256, 64, 4}, // memory is the limit
		{2, 256, 64, 2}, // cores are the limit
		{8, 32, 64, 1},  // budget smaller than one job: still one slot
		{8, 256, 0, 8},  // not memory-bound
		{0, 256, 64, 1}, // never below one
		{16, 1024, 64, 16},
	}
	for _, tt := range tests {
		if got := Slots(tt.cores, tt.budget, tt.job); got != tt.want {
			t.Errorf("Slots(%d, %d, %d) = %d, want %d", tt.cores, tt.budget, tt.job, got, tt.want)
		}
	}
}

func TestNewClampsArguments(t *testing.T) {
	p := New(0, -5)
	if p.Slots() != 1 {
		t.Errorf("Slots() = %d, want 1", p.Slots())
	}
	if Default().Slots() < 1 {
		t.Error("the default pool has no slots")
	}
}

func TestDoNeverRunsMoreThanSlotsAtOnce(t *testing.T) {
	const slots, jobs = 3, 12
	p := New(slots, jobs)
	var running, peak int32
	var wg sync.WaitGroup
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := p.Do(context.Background(), func() error {
				n := atomic.AddInt32(&running, 1)
				for {
					old := atomic.LoadInt32(&peak)
					if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				atomic.AddInt32(&running, -1)
				return nil
			})
			if err != nil {
				t.Errorf("Do: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&peak); got > slots || got < 1 {
		t.Errorf("peak concurrency = %d, want between 1 and %d", got, slots)
	}
}

// occupy takes every slot of p until the returned function is called.
func occupy(t *testing.T, p *Pool) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	var started sync.WaitGroup
	var done sync.WaitGroup
	for i := 0; i < p.Slots(); i++ {
		started.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			_ = p.Do(context.Background(), func() error {
				started.Done()
				<-hold
				return nil
			})
		}()
	}
	started.Wait()
	return func() {
		close(hold)
		done.Wait()
	}
}

func TestDoIsBusyWhenTheQueueIsFull(t *testing.T) {
	p := New(1, 0)
	release := occupy(t, p)
	defer release()
	ran := false
	err := p.Do(context.Background(), func() error { ran = true; return nil })
	if !errors.Is(err, ErrBusy) {
		t.Errorf("err = %v, want ErrBusy", err)
	}
	if ran {
		t.Error("a busy job must not run")
	}
}

func TestDoWaiterLeavesWhenItsContextEnds(t *testing.T) {
	p := New(1, 4)
	release := occupy(t, p)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ran := false
	err := p.Do(ctx, func() error { ran = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	if ran {
		t.Error("a job whose context ended must not run")
	}
	// The abandoned wait must have given its place in the queue back.
	if n := p.waiting.Load(); n != 0 {
		t.Errorf("waiting = %d after the waiter left, want 0", n)
	}
}

func TestDoWithAnEndedContextDoesNotRun(t *testing.T) {
	p := New(2, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	if err := p.Do(ctx, func() error { ran = true; return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Canceled", err)
	}
	if ran {
		t.Error("the job ran with a canceled context")
	}
}

func TestDoQueuedJobRunsWhenASlotFrees(t *testing.T) {
	p := New(1, 1)
	release := occupy(t, p)
	result := make(chan error, 1)
	go func() { result <- p.Do(context.Background(), func() error { return nil }) }()
	// Give the second job time to queue, then free the slot.
	time.Sleep(20 * time.Millisecond)
	release()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("queued job: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the queued job never ran")
	}
}

func TestDoReturnsTheJobsError(t *testing.T) {
	p := New(1, 0)
	want := errors.New("boom")
	if err := p.Do(context.Background(), func() error { return want }); err != want {
		t.Errorf("err = %v, want %v", err, want)
	}
}

func TestDoRecoversPanicsAndFreesTheSlot(t *testing.T) {
	p := New(1, 0)
	err := p.Do(context.Background(), func() error { panic("exploded") })
	if err == nil || !strings.Contains(err.Error(), "exploded") {
		t.Errorf("err = %v, want one that mentions the panic", err)
	}
	// The slot must be free again: with no wait queue a second job only runs
	// if nothing is holding the slot.
	if err := p.Do(context.Background(), func() error { return nil }); err != nil {
		t.Errorf("after a panic the pool is stuck: %v", err)
	}
}
