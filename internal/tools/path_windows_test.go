//go:build windows

package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// notLocalPaths are network and device paths, written every way Windows
// accepts them. 192.0.2.1 is a documentation address: nothing answers.
var notLocalPaths = []string{
	`\\192.0.2.1\share\x.txt`,
	`//192.0.2.1/share/x.txt`,
	`\/192.0.2.1\share\x.txt`,
	`\\192.0.2.1\share`,
	`\\?\UNC\192.0.2.1\share\x.txt`,
	`//?/UNC/192.0.2.1/share/x.txt`,
	`\\.\pipe\gomcp-test-none`,
	`//./pipe/gomcp-test-none`,
	`\\?\pipe\gomcp-test-none`,
	`\\.\PIPE\gomcp-test-none`,
	`\\?\GLOBALROOT\Device\NamedPipe\gomcp-test-none`,
	`\\.\C:\Windows\win.ini`,
	`\\?\C:\Windows\win.ini`,
	`C:\x\NUL`,
}

func TestCheckLocalPath(t *testing.T) {
	for _, p := range notLocalPaths {
		if err := checkLocalPath(expandPath(p)); err == nil || !strings.Contains(err.Error(), "network (UNC) or device path") {
			t.Errorf("checkLocalPath(%q) = %v", p, err)
		}
	}
	for _, p := range []string{"", "~", `~\x`, "rel/file", `C:\Windows\win.ini`, `/tmp/x`, `\Windows`, `Z:foo`, `C:\x\file.txt:stream`} {
		if err := checkLocalPath(expandPath(p)); err != nil {
			t.Errorf("checkLocalPath(%q) = %v", p, err)
		}
	}
}

func TestFileToolsRefuseNetworkAndDevicePaths(t *testing.T) {
	cs := connect(t, Config{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, p := range notLocalPaths {
			for tool, args := range map[string]map[string]any{
				"read_file":      {"path": p},
				"file_info":      {"path": p},
				"list_directory": {"path": p},
				"find_files":     {"path": p},
				"search_text":    {"path": p, "pattern": "x"},
				"write_file":     {"path": p, "content": "x"},
				"edit_file":      {"path": p, "old_text": "x", "new_text": "y"},
				"wait_for":       {"file": p, "pattern": "x", "timeout": 1},
			} {
				out, isErr := call(t, cs, tool, args)
				if !isErr || !strings.Contains(out, "network (UNC) or device path") {
					t.Errorf("%s %s = %q (error %v)", tool, p, out, isErr)
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("a file tool tried to reach a network or device path")
	}
}

func TestFileToolsRefuseLinkToNetworkPath(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "share")
	// Not os.Symlink: it would Stat the target, over the network.
	from, _ := syscall.UTF16PtrFromString(link)
	to, _ := syscall.UTF16PtrFromString(`\\192.0.2.1\share`)
	const dirLink, unprivileged = 0x1, 0x2 // SYMBOLIC_LINK_FLAG_*
	if err := syscall.CreateSymbolicLink(from, to, dirLink|unprivileged); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	cs := connect(t, Config{})
	fails(t, cs, "read_file", map[string]any{"path": filepath.Join(link, "x.txt")}, "network (UNC) or device path")
	fails(t, cs, "list_directory", map[string]any{"path": link}, "network (UNC) or device path")
	fails(t, cs, "write_file", map[string]any{"path": link, "content": "x"}, "network (UNC) or device path")
}

// Junctions (which can only lead to local volumes) are followed as before.
func TestFileToolsFollowJunction(t *testing.T) {
	dir := t.TempDir()
	real, junction := filepath.Join(dir, "real"), filepath.Join(dir, "junction")
	os.Mkdir(real, 0o755)
	os.WriteFile(filepath.Join(real, "f.txt"), []byte("through\n"), 0o644)
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, real).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	cs := connect(t, Config{})
	contains(t, ok(t, cs, "read_file", map[string]any{"path": filepath.Join(junction, "f.txt")}), "through")
	ok(t, cs, "write_file", map[string]any{"path": filepath.Join(junction, "f.txt"), "content": "written\n"})
	if got := readString(t, filepath.Join(real, "f.txt")); got != "written\n" {
		t.Errorf("file = %q", got)
	}
}

// A file written in place keeps its attributes.
func TestWriteFileKeepsAttributes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hidden.txt")
	os.WriteFile(path, []byte("old\n"), 0o644)
	p, _ := syscall.UTF16PtrFromString(path)
	if err := syscall.SetFileAttributes(p, syscall.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	attrs, err := syscall.GetFileAttributes(p)
	if err != nil || attrs&syscall.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Errorf("attributes %#x, %v: the hidden flag was lost", attrs, err)
	}
	if got := readString(t, path); got != "edited\n" {
		t.Errorf("file = %q", got)
	}
}

// A drive letter mapped to a share is a network path. The mapping is
// faked: making a real one needs a share.
func TestCheckLocalPathMappedDrive(t *testing.T) {
	sys := filepath.VolumeName(os.Getenv("SystemRoot"))
	if sys == "" {
		sys = "C:"
	}
	if got := getDriveType(sys + `\`); got != 3 { // DRIVE_FIXED
		t.Errorf("GetDriveType(%s) = %d", sys, got)
	}
	real := getDriveType
	defer func() { getDriveType = real }()
	getDriveType = func(root string) uint32 {
		if strings.EqualFold(root, `Q:\`) {
			return driveRemote
		}
		return real(root)
	}
	for _, p := range []string{`Q:\x.txt`, `q:/dir/x.txt`, `Q:x.txt`} {
		if err := checkLocalPath(expandPath(p)); err == nil || !strings.Contains(err.Error(), "network (UNC) or device path") {
			t.Errorf("checkLocalPath(%q) = %v", p, err)
		}
	}
	if err := checkLocalPath(sys + `\Windows\win.ini`); err != nil {
		t.Errorf("checkLocalPath on the system drive = %v", err)
	}
}
