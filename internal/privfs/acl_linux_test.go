package privfs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestParentsACL: a group-writable parent of the user's own group is
// refused when it has a POSIX ACL, as its group bits are then the ACL
// mask: here they let uid 65534 write it. With the mask narrowed
// (chmod g-w) it is fine.
func TestParentsACL(t *testing.T) {
	parent := filepath.Join(safeBase(t), "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(parent, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	// setfacl -m u:65534:rwx,m::rwx,o::r-x
	le := binary.LittleEndian
	acl := le.AppendUint32(nil, 2) // version
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{0x01, 7, ^uint32(0)}, // owner
		{0x02, 7, 65534},      // named user
		{0x04, 7, ^uint32(0)}, // owning group
		{0x10, 7, ^uint32(0)}, // mask
		{0x20, 5, ^uint32(0)}, // other
	} {
		acl = le.AppendUint16(acl, e.tag)
		acl = le.AppendUint16(acl, e.perm)
		acl = le.AppendUint32(acl, e.id)
	}
	if err := syscall.Setxattr(parent, "system.posix_acl_access", acl, 0); err != nil {
		t.Skipf("cannot set a POSIX ACL here: %v", err)
	}
	if fi, err := os.Stat(parent); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o775 {
		t.Fatalf("mode with the ACL: %04o, want 0775", fi.Mode().Perm())
	}
	dir := filepath.Join(parent, "gomcp")
	wantErr(t, MkdirAll(dir), "has an ACL")
	wantErr(t, MkdirAll(dir), "chmod g-w "+parent)

	if err := os.Chmod(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(dir); err != nil {
		t.Errorf("with the ACL mask narrowed: %v", err)
	}
}
