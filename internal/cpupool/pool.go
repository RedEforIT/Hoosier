// Package cpupool bounds how many CPU- or memory-heavy jobs run at once.
//
// It is a counting semaphore with a bounded wait queue, not a set of worker
// goroutines: Do runs the job on the caller's own goroutine once a slot is
// free. That keeps panics, contexts and results simple, and the callers that
// matter already have a goroutine of their own (a Lua state, or a future).
//
// One pool is shared by every application and every Lua state in the process,
// and it is separate from the Lua state pool, so a burst of password hashes
// cannot use up the states that serve other requests.
package cpupool

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

// ErrBusy is returned when the queue of waiting jobs is already full.
var ErrBusy = errors.New("cpupool: too many jobs waiting")

// Pool runs at most Slots jobs at a time and lets at most maxWait more wait.
type Pool struct {
	slots   chan struct{}
	maxWait int32
	waiting atomic.Int32
}

// New returns a pool with the given number of slots (at least 1) and wait
// queue length (0 means no waiting: a job that finds every slot taken fails
// at once with ErrBusy).
func New(slots, maxWait int) *Pool {
	if slots < 1 {
		slots = 1
	}
	if maxWait < 0 {
		maxWait = 0
	}
	return &Pool{slots: make(chan struct{}, slots), maxWait: int32(maxWait)}
}

// Slots is how many jobs the number of cores and a memory budget allow:
// min(cores, budgetMiB / jobMiB), never below 1. jobMiB <= 0 means the jobs
// are not memory-bound and only cores count.
func Slots(cores, budgetMiB, jobMiB int) int {
	n := cores
	if jobMiB > 0 {
		if byMemory := budgetMiB / jobMiB; byMemory < n {
			n = byMemory
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// ForMemory returns a pool sized by Slots for the machine's cores, with a wait
// queue of four jobs per slot.
func ForMemory(budgetMiB, jobMiB int) *Pool {
	n := Slots(runtime.GOMAXPROCS(0), budgetMiB, jobMiB)
	return New(n, 4*n)
}

var (
	defaultOnce sync.Once
	defaultPool *Pool
)

// Default is the pool used when none is configured: a 256 MiB budget for jobs
// of 64 MiB, shared by the whole process.
func Default() *Pool {
	defaultOnce.Do(func() { defaultPool = ForMemory(256, 64) })
	return defaultPool
}

// Slots reports how many jobs may run at once.
func (p *Pool) Slots() int { return cap(p.slots) }

// Do runs fn once a slot is free and returns its error. It returns ErrBusy
// when the wait queue is full, and ctx's error when ctx ends before a slot
// frees up (or before fn starts). Once fn is running it is not interrupted;
// fn is responsible for being short. A panic in fn is returned as an error.
func (p *Pool) Do(ctx context.Context, fn func() error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case p.slots <- struct{}{}:
	default:
		if p.waiting.Add(1) > p.maxWait {
			p.waiting.Add(-1)
			return ErrBusy
		}
		select {
		case p.slots <- struct{}{}:
			p.waiting.Add(-1)
		case <-ctx.Done():
			p.waiting.Add(-1)
			return ctx.Err()
		}
	}
	defer func() { <-p.slots }()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cpupool: job panicked: %v", r)
		}
	}()
	// The context may have ended in the same moment a slot became free.
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}
