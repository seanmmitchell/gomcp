//go:build linux || darwin || freebsd

package tools

import "syscall"

// diskUsage reports the size of the file system holding path, the space
// available to unprivileged users, and the used percentage as df shows it.
func diskUsage(path string) (total, avail int64, usedPct float64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, false
	}
	bs := int64(st.Bsize)
	total = int64(st.Blocks) * bs
	avail = int64(st.Bavail) * bs
	used := (int64(st.Blocks) - int64(st.Bfree)) * bs
	if used+avail > 0 {
		usedPct = 100 * float64(used) / float64(used+avail)
	}
	return total, avail, usedPct, total > 0
}
