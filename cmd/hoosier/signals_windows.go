//go:build windows

package main

import "os"

// Windows has no SIGHUP; reload with -watch instead.
var reloadSignals []os.Signal
