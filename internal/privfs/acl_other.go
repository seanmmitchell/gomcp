//go:build unix && !linux

package privfs

// hasACL reports false: only Linux's POSIX ACLs are checked.
func hasACL(string) (bool, error) { return false, nil }
