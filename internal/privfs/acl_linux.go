package privfs

import (
	"errors"
	"syscall"
)

// hasACL reports whether path has an extended POSIX ACL. Its group
// permission bits are then the ACL mask, the most that named users and
// groups get, so group write can mean that other users may write it.
func hasACL(path string) (bool, error) {
	_, err := syscall.Getxattr(path, "system.posix_acl_access", nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ENODATA), errors.Is(err, syscall.EOPNOTSUPP):
		return false, nil // none, or a file system without ACLs
	}
	return false, err
}
