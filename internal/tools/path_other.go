//go:build !windows

package tools

// checkLocalPath has nothing to refuse outside Windows (see path_windows.go).
func checkLocalPath(string) error { return nil }

// filterReparse: only Windows refuses to open in an os.Root what a filter
// driver presents (see path_windows.go).
func filterReparse(error, string) bool { return false }
