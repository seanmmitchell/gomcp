//go:build unix && !linux

package audit

import (
	"errors"
	"syscall"
	"time"
)

// processInfo reports whether process pid exists, and whether that could
// be told at all. When it started is not known here.
func processInfo(pid int) (alive bool, started time.Time, known bool) {
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM): // EPERM: another user's
		return true, time.Time{}, true
	case errors.Is(err, syscall.ESRCH):
		return false, time.Time{}, true
	}
	return false, time.Time{}, false
}
