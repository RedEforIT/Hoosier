package main

import (
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
)

// Garbage collector tuning.
//
// A request builds a lot of short-lived data (Lua tables, html nodes) while
// the live heap stays small: the Lua states and the app's own data. With Go's
// default GOGC=100 the collector then runs every few requests, and every cycle
// stops the world. Measured through the real request pipeline (a multi-core laptop, html
// page of 100 items): the default scaled 3.4x on 8 cores; with the collector
// out of the way it scaled 6.0x and each request took about 35% less time at
// one core. The cost grows with the core count, so the default does too.
//
// The price is memory: the heap can grow to (1 + GOGC/100) times the live
// heap before a cycle starts. Measured over HTTP at 8 cores (page route, one
// machine, about 20 MiB live): GOGC=100 gave 10.6k req/s at 44 MiB resident,
// 800 gave 17.9k at 162 MiB, 1600 gave 20.9k at 277 MiB, 3200 gave 21.7k at
// 598 MiB. Past about 1600 the extra memory buys almost nothing. An app with a
// large live heap multiplies those figures; -memory-limit-mib makes the
// collector work harder as the process nears a ceiling.

const (
	gcMiB            = 1 << 20
	maxAutoGCPercent = 1600
)

// autoGCPercent is the default GOGC for a machine with the given number of
// usable cores: 200 per core, capped at 1600 (200 on one core, 800 on four).
// These numbers come from one machine; revisit them with measurements from
// others.
func autoGCPercent(cores int) int {
	if cores < 1 {
		cores = 1
	}
	p := 200 * cores
	if p > maxAutoGCPercent {
		p = maxAutoGCPercent
	}
	return p
}

// applyGC sets the collector's target. Precedence, highest first: an explicit
// flag (percent > 0, limitMiB > 0), then the GOGC / GOMEMLIMIT environment
// variables, which the Go runtime has already read, then the automatic default
// for the percentage. With no flag and no GOMEMLIMIT there is no memory limit.
func applyGC(logger *slog.Logger, percent int, limitMiB int64) {
	switch {
	case percent > 0:
		debug.SetGCPercent(percent)
	case os.Getenv("GOGC") != "":
		// The operator set it; the runtime already applied it.
	default:
		percent = autoGCPercent(runtime.GOMAXPROCS(0))
		debug.SetGCPercent(percent)
	}
	if limitMiB > 0 {
		debug.SetMemoryLimit(limitMiB * gcMiB)
	}
	// gc_percent is 0 when the GOGC environment variable decides.
	logger.Info("gc configured", "gc_percent", percent, "memory_limit_mib", limitMiB, "cores", runtime.GOMAXPROCS(0))
}
