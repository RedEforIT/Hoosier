package main

import (
	"fmt"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

// Defaults for the flags below. They match luaapi.DefaultPasswordParams (64 MiB,
// 3 passes) and cpupool.Default (a 256 MiB budget).
const (
	defaultPasswordMemoryMiB = 64
	defaultPasswordTime      = 3
	defaultCPUBudgetMiB      = 256
)

// passwordSetup turns the password flags into the argon2id costs for new
// hashes and the pool that limits how many run at once. The costs are checked
// with PasswordParams.Validate (memory 19 to 256 MiB, 1 to 10 passes); the
// pool has min(cores, budget / memory) slots, and never fewer than one, so a
// budget smaller than one hash still lets hashing work, one at a time.
func passwordSetup(memoryMiB, passes, budgetMiB int) (luaapi.PasswordParams, *cpupool.Pool, error) {
	// Bound the integers before converting them, so a huge flag value cannot
	// wrap around into a valid-looking small one.
	if memoryMiB < 0 || memoryMiB > 4096 {
		return luaapi.PasswordParams{}, nil, fmt.Errorf("-password-memory-mib %d is out of range", memoryMiB)
	}
	if passes < 0 || passes > 1000 {
		return luaapi.PasswordParams{}, nil, fmt.Errorf("-password-time %d is out of range", passes)
	}
	params := luaapi.PasswordParams{MemoryKiB: uint32(memoryMiB) * 1024, Time: uint32(passes), Threads: 1}
	if err := params.Validate(); err != nil {
		return luaapi.PasswordParams{}, nil, fmt.Errorf("%w (-password-memory-mib %d, -password-time %d)", err, memoryMiB, passes)
	}
	if budgetMiB < 1 || budgetMiB > 1<<20 {
		return luaapi.PasswordParams{}, nil, fmt.Errorf("-cpu-memory-budget-mib %d is out of range (1 to %d)", budgetMiB, 1<<20)
	}
	return params, cpupool.ForMemory(budgetMiB, memoryMiB), nil
}
