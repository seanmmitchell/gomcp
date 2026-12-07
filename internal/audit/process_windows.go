//go:build windows

package audit

import (
	"errors"
	"syscall"
	"time"
)

// processInfo reports whether process pid exists, when it started, and
// whether that could be told at all.
func processInfo(pid int) (alive bool, started time.Time, known bool) {
	const (
		queryLimitedInformation = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
		invalidParameter        = syscall.Errno(87)
		stillActive             = 259
	)
	h, err := syscall.OpenProcess(queryLimitedInformation, false, uint32(pid))
	switch {
	case errors.Is(err, syscall.ERROR_ACCESS_DENIED): // another user's
		return true, time.Time{}, true
	case errors.Is(err, invalidParameter): // no such process
		return false, time.Time{}, true
	case err != nil:
		return false, time.Time{}, false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false, time.Time{}, false
	}
	if code != stillActive {
		return false, time.Time{}, true
	}
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return true, time.Time{}, true
	}
	return true, time.Unix(0, created.Nanoseconds()), true
}
