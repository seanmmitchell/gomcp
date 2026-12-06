//go:build !(linux || darwin || freebsd)

package tools

func diskUsage(string) (total, avail int64, usedPct float64, ok bool) { return 0, 0, 0, false }
