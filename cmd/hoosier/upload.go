package main

import (
	"fmt"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
)

const (
	defaultUploadMemoryMiB = 64
	maxUploadMemoryMiB     = 64 * 1024 // 64 GiB
)

// uploadSetup builds the one budget that every application shares for the
// memory request bodies hold at once. Bodies are buffered in memory (nothing
// is spooled to disk), so this is what keeps a few large uploads from using all
// the memory the process has.
func uploadSetup(memoryMiB int64) (*appmgr.Budget, error) {
	if memoryMiB < 1 || memoryMiB > maxUploadMemoryMiB {
		return nil, fmt.Errorf("-upload-memory-mib must be between 1 and %d", maxUploadMemoryMiB)
	}
	return appmgr.NewBudget(memoryMiB << 20), nil
}
