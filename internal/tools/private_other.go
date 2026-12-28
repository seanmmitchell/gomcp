//go:build !linux && !darwin && !windows && !freebsd

package tools

import "os"

// openedPath: the system gives no path for an open file here, so
// checkOpen compares the open file with the private paths alone.
func openedPath(*os.File) (string, bool) { return "", false }
