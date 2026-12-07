//go:build !unix

package main

import (
	"os"
	"syscall"
)

// catchSignals returns the signals that start a graceful shutdown: tool
// calls in flight are cancelled, waited for and recorded.
func catchSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}
