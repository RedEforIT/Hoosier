package main

import (
	"fmt"

	"git.initstack.org/initstack/Hoosier/internal/session"
)

const (
	defaultSessionMemoryMiB = 64
	maxSessionMemoryMiB     = 4096
)

// sessionSetup builds the one session store every application shares (keys
// include the application's name, so they cannot see each other's sessions).
// The caller closes it on shutdown.
func sessionSetup(memoryMiB int) (*session.Memory, error) {
	if memoryMiB < 1 || memoryMiB > maxSessionMemoryMiB {
		return nil, fmt.Errorf("-session-memory-mib must be between 1 and %d", maxSessionMemoryMiB)
	}
	return session.NewMemory(session.MemoryOptions{MaxBytes: int64(memoryMiB) << 20}), nil
}
