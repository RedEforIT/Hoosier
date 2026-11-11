package main

import (
	"runtime"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

func TestPasswordSetupDefaultsMatchTheModuleDefaults(t *testing.T) {
	params, pool, err := passwordSetup(defaultPasswordMemoryMiB, defaultPasswordTime, defaultCPUBudgetMiB)
	if err != nil {
		t.Fatal(err)
	}
	if params != luaapi.DefaultPasswordParams {
		t.Errorf("flag defaults give %+v, module defaults are %+v", params, luaapi.DefaultPasswordParams)
	}
	// 256 MiB budget / 64 MiB per hash = 4, or fewer on a machine with fewer cores.
	want := min(runtime.GOMAXPROCS(0), 4)
	if got := pool.Slots(); got != want {
		t.Errorf("slots = %d, want %d", got, want)
	}
}

func TestPasswordSetupPoolSize(t *testing.T) {
	cores := runtime.GOMAXPROCS(0)
	tests := []struct {
		name              string
		memMiB, budgetMiB int
		want              int
	}{
		{"budget smaller than one hash still allows one", 64, 8, 1},
		{"budget for exactly one", 64, 64, 1},
		{"memory is the limit", 64, 128, min(cores, 2)},
		{"cores are the limit", 19, 1 << 20, cores},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, pool, err := passwordSetup(tt.memMiB, defaultPasswordTime, tt.budgetMiB)
			if err != nil {
				t.Fatal(err)
			}
			if got := pool.Slots(); got != tt.want {
				t.Errorf("slots = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestPasswordSetupRejectsBadValues(t *testing.T) {
	tests := []struct {
		name                   string
		memMiB, passes, budget int
		wantInErr              string
	}{
		{"memory below the minimum", 18, 3, 256, "-password-memory-mib"},
		{"memory above the maximum", 257, 3, 1024, "-password-memory-mib"},
		{"memory negative", -1, 3, 256, "-password-memory-mib"},
		{"memory that would wrap a uint32", 1 << 22, 3, 256, "-password-memory-mib"},
		{"zero passes", 64, 0, 256, "-password-time"},
		{"too many passes", 64, 11, 256, "-password-time"},
		{"passes that would wrap a uint32", 64, 1 << 32, 256, "-password-time"},
		{"zero budget", 64, 3, 0, "-cpu-memory-budget-mib"},
		{"absurd budget", 64, 3, 1<<20 + 1, "-cpu-memory-budget-mib"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := passwordSetup(tt.memMiB, tt.passes, tt.budget)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.wantInErr) {
				t.Errorf("error %q does not name %s", err, tt.wantInErr)
			}
		})
	}
}

// Bad password flags are usage errors (exit 2) and must stop startup before
// anything is loaded.
func TestServeRejectsBadPasswordFlags(t *testing.T) {
	app := writeApp(t, "")
	tests := [][]string{
		{"serve", "-app", app, "-password-memory-mib", "8"},
		{"serve", "-app", app, "-password-time", "0"},
		{"serve", "-app", app, "-cpu-memory-budget-mib", "0"},
		{"serve", "-app", app, "-password-memory-mib", "not-a-number"},
	}
	for _, args := range tests {
		if got := run(args); got != 2 {
			t.Errorf("run(%v) = %d, want 2", args, got)
		}
	}
}
