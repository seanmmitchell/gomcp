//go:build !windows

package tools

// checkLocalPath has nothing to refuse outside Windows (see path_windows.go).
func checkLocalPath(string) error { return nil }
