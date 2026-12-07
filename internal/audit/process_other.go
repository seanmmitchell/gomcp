//go:build !unix && !windows

package audit

import "time"

// processInfo cannot tell on this system.
func processInfo(pid int) (alive bool, started time.Time, known bool) {
	return false, time.Time{}, false
}
