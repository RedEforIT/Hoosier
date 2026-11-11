package main

import (
	"io"
	"log/slog"
	"runtime/debug"
	"testing"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestAutoGCPercent(t *testing.T) {
	cases := []struct{ cores, want int }{
		{-3, 200}, {0, 200}, {1, 200}, {2, 400}, {4, 800}, {7, 1400}, {8, 1600}, {64, 1600},
	}
	for _, c := range cases {
		if got := autoGCPercent(c.cores); got != c.want {
			t.Errorf("autoGCPercent(%d) = %d, want %d", c.cores, got, c.want)
		}
	}
	prev := 0
	for cores := 1; cores <= 128; cores++ {
		p := autoGCPercent(cores)
		if p < prev {
			t.Fatalf("not monotonic at %d cores: %d after %d", cores, p, prev)
		}
		prev = p
	}
}

// currentGCPercent reads the setting by writing and restoring it.
func currentGCPercent() int {
	old := debug.SetGCPercent(100)
	debug.SetGCPercent(old)
	return old
}

func TestApplyGCFlagWins(t *testing.T) {
	old := debug.SetGCPercent(100)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	t.Setenv("GOGC", "50")
	applyGC(discardLogger(), 300, 0)
	if got := currentGCPercent(); got != 300 {
		t.Errorf("gc percent = %d, want 300 (flag beats environment)", got)
	}
}

func TestApplyGCEnvironmentIsLeftAlone(t *testing.T) {
	old := debug.SetGCPercent(123)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	t.Setenv("GOGC", "50")
	applyGC(discardLogger(), 0, 0)
	if got := currentGCPercent(); got != 123 {
		t.Errorf("gc percent = %d, want 123 (untouched when GOGC is set)", got)
	}
}

func TestApplyGCAutoDefault(t *testing.T) {
	old := debug.SetGCPercent(100)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	t.Setenv("GOGC", "")
	applyGC(discardLogger(), 0, 0)
	got := currentGCPercent()
	if got < 200 || got > maxAutoGCPercent {
		t.Errorf("auto gc percent = %d, want between 200 and %d", got, maxAutoGCPercent)
	}
}

func TestApplyGCMemoryLimit(t *testing.T) {
	oldLimit := debug.SetMemoryLimit(-1)
	oldPct := debug.SetGCPercent(100)
	t.Cleanup(func() {
		debug.SetMemoryLimit(oldLimit)
		debug.SetGCPercent(oldPct)
	})
	applyGC(discardLogger(), 0, 512)
	if got := debug.SetMemoryLimit(-1); got != 512*gcMiB {
		t.Errorf("memory limit = %d, want %d", got, 512*gcMiB)
	}
}

func TestServeRejectsNegativeGCFlags(t *testing.T) {
	for _, flag := range []string{"-gc-percent=-1", "-memory-limit-mib=-5"} {
		if code := run([]string{"serve", "-app", t.TempDir(), flag}); code != 2 {
			t.Errorf("serve %s: exit code %d, want 2", flag, code)
		}
	}
}
