//go:build windows

package tools

// openNonblock: Windows has none (the callers check the open file instead).
const openNonblock = 0
