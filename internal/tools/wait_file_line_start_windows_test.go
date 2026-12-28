package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWaitFileLockedStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteString("not "); err != nil {
		t.Fatal(err)
	}
	var ov windows.Overlapped
	h := windows.Handle(f.Fd())
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 4, 0, &ov); err != nil {
		t.Fatal(err)
	}
	// A second handle can stat the file but cannot read the initial boundary.
	_, _, err = waitFile(waitIn{File: path}, regexp.MustCompile("^ready$"), nil)
	if err == nil || !strings.Contains(err.Error(), "cannot read the end") {
		t.Fatalf("missing initial read error: %v", err)
	}
}

func TestWaitFileBusyStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(path, []byte("not "), 0600); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file size is available, but this writer denies read sharing.
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	_, _, err = waitFile(waitIn{File: path}, regexp.MustCompile("^ready$"), nil)
	if err == nil || !strings.Contains(err.Error(), "cannot read the end") {
		t.Fatalf("missing initial open error: %v", err)
	}
}
