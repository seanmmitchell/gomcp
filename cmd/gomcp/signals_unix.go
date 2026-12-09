//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// catchSignals returns the signals that start a graceful shutdown (tool
// transport waiters finish and accepted work can continue): Ctrl-C, TERM
// and a hangup, as when the terminal or SSH session goes away. It also
// catches SIGPIPE, and hangups after the first, for good: over stdio the
// client may close stdin, stdout and stderr while calls run; a write to
// them then fails with EPIPE instead of killing gomcp, and the calls are
// still recorded. Notify, not Ignore: children would inherit SIG_IGN.
func catchSignals() []os.Signal {
	stop := []os.Signal{os.Interrupt, syscall.SIGTERM}
	catch := []os.Signal{syscall.SIGPIPE}
	if !signal.Ignored(syscall.SIGHUP) { // else started with nohup: keep it so
		stop = append(stop, syscall.SIGHUP)
		catch = append(catch, syscall.SIGHUP)
	}
	signal.Notify(make(chan os.Signal, 1), catch...)
	return stop
}
