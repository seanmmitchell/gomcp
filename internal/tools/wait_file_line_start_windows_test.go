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
