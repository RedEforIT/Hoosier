//go:build !windows

package main

import (
	"os"
	"syscall"
)

// reloadSignals ask the server to reload its applications.
var reloadSignals = []os.Signal{syscall.SIGHUP}
