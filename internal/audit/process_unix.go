//go:build unix && !linux

package audit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processInfo reports whether process pid exists, and whether that could
// be told at all. BSD ps exposes the start time and zombie state.
func processInfo(pid int) (alive bool, started time.Time, known bool) {
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM): // EPERM: another user's
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "stat=", "-o", "lstart=")
		cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC0")
		out, err := cmd.Output()
		fields := strings.Fields(string(out))
		if err == nil && len(fields) > 1 {
			if strings.HasPrefix(fields[0], "Z") {
				return false, time.Time{}, true
			}
			started, _ = time.Parse(time.ANSIC, strings.Join(fields[1:], " "))
		}
		return true, started, true
	case errors.Is(err, syscall.ESRCH):
		return false, time.Time{}, true
	}
	return false, time.Time{}, false
}
