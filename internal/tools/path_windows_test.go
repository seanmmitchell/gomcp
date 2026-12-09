//go:build windows

package tools

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// A junction to a local directory is followed as before. (Windows refuses
// one to a share, but not one to \??\pipe\: see
// TestFileToolsRefuseJunctionToPipe.)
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

var (
	procCreateNamedPipeW = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateNamedPipeW")
	procConnectNamedPipe = syscall.NewLazyDLL("kernel32.dll").NewProc("ConnectNamedPipe")
)

const (
	errPipeListening     = syscall.Errno(536) // ERROR_PIPE_LISTENING: no client came
	pipeAccessDuplex     = 0x3
	pipeNowait           = 0x1
	fsctlSetReparsePoint = 0x000900A4
	reparseTagMountPoint = 0xA0000003
)

// listenPipe makes the named pipe \\.\pipe\name, which a client can
// connect to once and which never blocks, and returns a function that
// reports whether a client came.
func listenPipe(t *testing.T, name string) (came func() bool) {
	t.Helper()
	p, _ := syscall.UTF16PtrFromString(`\\.\pipe\` + name)
	h, _, err := procCreateNamedPipeW.Call(uintptr(unsafe.Pointer(p)), pipeAccessDuplex, pipeNowait, 1, 512, 512, 0, 0)
	if syscall.Handle(h) == syscall.InvalidHandle {
		t.Fatalf("CreateNamedPipe: %v", err)
	}
	t.Cleanup(func() { syscall.CloseHandle(syscall.Handle(h)) })
	return func() bool {
		// In PIPE_NOWAIT mode this does not wait: it tells whether a client
		// connected (and maybe left) or none has.
		r, _, err := procConnectNamedPipe.Call(h, 0)
		return r != 0 || err != errPipeListening
	}
}

// makeMountPoint makes the directory link a mount point (junction) whose
// target is the NT path target, which mklink /J does not take. link's last
// name is taken as it is (see checkLinks): it may be "j " or "NUL".
func makeMountPoint(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Mkdir(literal(link), 0o755); err != nil {
		t.Fatal(err)
	}
	// Before t.TempDir's cleanup, which would take "NUL" for the device.
	t.Cleanup(func() { os.Remove(literal(link)) })
	p, _ := syscall.UTF16PtrFromString(literal(link))
	h, err := syscall.CreateFile(p, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(h)
	sub, _ := syscall.UTF16FromString(target) // with its NUL; the print name is empty
	names := append(sub, 0)
	var b bytes.Buffer
	for _, v := range []any{uint32(reparseTagMountPoint), uint16(8 + 2*len(names)), uint16(0),
		uint16(0), uint16(2 * (len(sub) - 1)), uint16(2 * len(sub)), uint16(0), names} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	var n uint32
	if err := syscall.DeviceIoControl(h, fsctlSetReparsePoint, &b.Bytes()[0], uint32(b.Len()), nil, 0, &n, nil); err != nil {
		t.Skipf("FSCTL_SET_REPARSE_POINT: %v", err)
	}
}

// TestFileToolsRefuseJunctionToPipe: any user can make a junction to the
// named pipe file system, as \??\pipe\ or by another NT path. The file
// tools refuse a path through one as a device path, without connecting to
// the pipe. So they do through a junction whose name Windows would clean
// up as the last name of a path (trailing spaces and dots cut, NUL a
// device), but takes as it is before another name.
func TestFileToolsRefuseJunctionToPipe(t *testing.T) {
	name := fmt.Sprintf("gomcp-test-%d", time.Now().UnixNano())
	came := listenPipe(t, name)
	cs := connect(t, Config{})
	type junction struct{ name, target string }
	var junctions []junction
	for _, target := range []string{`\??\pipe\`, `\Device\NamedPipe\`, `\GLOBAL??\pipe\`, `\DosDevices\pipe\`} {
		junctions = append(junctions, junction{"p", target})
	}
	for _, n := range []string{"j ", "j. ", "j  ", "NUL"} {
		junctions = append(junctions, junction{n, `\??\pipe\`})
	}
	for i, jn := range junctions {
		target := jn.target
		j := filepath.Join(t.TempDir(), jn.name)
		makeMountPoint(t, j, target)
		// The junction does lead to the pipes, and a client is noticed.
		control := fmt.Sprintf("%s-control-%d", name, i)
		connected := listenPipe(t, control)
		if f, err := os.Open(filepath.Join(j, control)); err == nil {
			f.Close()
		}
		if !connected() {
			t.Fatalf("opening a pipe through the junction %q to %s did not connect to it", jn.name, target)
		}
		refusePipe(t, cs, j, name)
	}
	if came() {
		t.Error("a file tool connected to the pipe")
	}
}

// refusePipe checks that the file tools refuse the pipe name through the
// junction j, as a network or device path.
func refusePipe(t *testing.T, cs *mcp.ClientSession, j, name string) {
	t.Helper()
	pipe := filepath.Join(j, name)
	for tool, args := range map[string]map[string]any{
		"read_file":   {"path": pipe},
		"file_info":   {"path": pipe},
		"search_text": {"path": pipe, "pattern": "x"},
		"write_file":  {"path": pipe, "content": "x"},
		"edit_file":   {"path": pipe, "old_text": "x", "new_text": "y"},
		"wait_for":    {"file": pipe, "pattern": "x", "timeout": 1},
	} {
		fails(t, cs, tool, args, "network (UNC) or device path")
	}
	fails(t, cs, "wait_for", map[string]any{"file": pipe, "timeout": 1}, "network (UNC) or device path")
	for _, tool := range []string{"list_directory", "find_files"} {
		if full, _ := syscall.FullPath(j); full != j && !strings.HasPrefix(full, `\\`) {
			// The last name of the path is "j ": Windows opens "j", which
			// does not exist, not the junction.
			fails(t, cs, tool, map[string]any{"path": j}, "")
			continue
		}
		fails(t, cs, tool, map[string]any{"path": j}, "network (UNC) or device path")
	}
}

// TestFileToolsRefuseUnreadableJunction: a user can deny everyone a look
// at a junction of theirs, and at the directory it is in, which Windows
// still goes through. The file tools refuse a path they cannot check.
func TestFileToolsRefuseUnreadableJunction(t *testing.T) {
	name := fmt.Sprintf("gomcp-test-%d", time.Now().UnixNano())
	came := listenPipe(t, name)
	control := listenPipe(t, name+"-control")
	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	j := filepath.Join(parent, "p")
	makeMountPoint(t, j, `\??\pipe\`)
	tok, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid, err := u.User.Sid.String()
	if err != nil {
		t.Fatal(err)
	}
	icacls := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
			t.Fatalf("icacls %q: %v: %s", args, err, out)
		}
	}
	icacls(j, "/L", "/deny", "*"+sid+":(F)")
	t.Cleanup(func() { icacls(j, "/L", "/remove:d", "*"+sid) })
	icacls(parent, "/deny", "*"+sid+":(RD,REA,RA)")
	t.Cleanup(func() { icacls(parent, "/remove:d", "*"+sid) })
	if _, err := os.Lstat(j); err == nil {
		t.Skip("the junction can still be looked at")
	}
	if f, err := os.Open(filepath.Join(j, name+"-control")); err == nil {
		f.Close()
	}
	if !control() {
		t.Fatal("opening a pipe through the junction did not connect to it")
	}
	refusePipe(t, connect(t, Config{}), j, name)
	// The refusal points to bash only where it is enabled.
	pipe := filepath.Join(j, name)
	contains(t, failsWith(t, connect(t, Config{}), pipe), "cannot check", "use the bash tool")
	lacks(t, failsWith(t, connect(t, Config{Disabled: []string{"bash"}}), pipe), "bash")
	if came() {
		t.Error("a file tool connected to the pipe")
	}
}

// failsWith returns read_file's refusal of path.
func failsWith(t *testing.T, cs *mcp.ClientSession, path string) string {
	t.Helper()
	out, isErr := call(t, cs, "read_file", map[string]any{"path": path})
	if !isErr {
		t.Fatalf("read_file %s = %q", path, out)
	}
	return out
}

// TestPathRefusalBashHint: a refused network or device path, or a link to
// one, points to the bash tool only on a server where it is enabled.
func TestPathRefusalBashHint(t *testing.T) {
	j := filepath.Join(t.TempDir(), "p")
	makeMountPoint(t, j, `\??\pipe\`)
	for _, path := range []string{`\\.\pipe\gomcp-test-none`, filepath.Join(j, "gomcp-test-none")} {
		contains(t, failsWith(t, connect(t, Config{}), path), "network (UNC) or device path", "; use the bash tool")
		out := failsWith(t, connect(t, Config{Disabled: []string{"bash"}}), path)
		contains(t, out, "network (UNC) or device path")
		lacks(t, out, "bash")
	}
}

// reparseData is a REPARSE_DATA_BUFFER of tag (a symlink with flags, or a
// junction) whose target is sub; its print name is empty.
func reparseData(tag uint32, flags uint32, sub string) []byte {
	names := append(utf16.Encode([]rune(sub)), 0)
	var b bytes.Buffer
	head := []any{tag, uint16(0), uint16(0), uint16(0), uint16(2 * (len(names) - 1)), uint16(2 * len(names)), uint16(0)}
	if tag == syscall.IO_REPARSE_TAG_SYMLINK {
		head = append(head, flags)
	}
	for _, v := range append(head, names) {
		binary.Write(&b, binary.LittleEndian, v)
	}
	return b.Bytes()
}

func TestParseReparse(t *testing.T) {
	for _, c := range []struct {
		data     []byte
		tag      uint32
		target   string
		relative bool
	}{
		{reparseData(syscall.IO_REPARSE_TAG_SYMLINK, 1, `..\x`), syscall.IO_REPARSE_TAG_SYMLINK, `..\x`, true},
		{reparseData(syscall.IO_REPARSE_TAG_SYMLINK, 0, `\??\C:\x`), syscall.IO_REPARSE_TAG_SYMLINK, `\??\C:\x`, false},
		{reparseData(ioReparseTagMountPoint, 0, `\??\pipe\`), ioReparseTagMountPoint, `\??\pipe\`, false},
		{[]byte{0x1a, 0, 0, 0x90, 0, 0, 0, 0}, 0x9000001a, "", false}, // a cloud file
	} {
		tag, target, relative, err := parseReparse(c.data)
		if err != nil || tag != c.tag || target != c.target || relative != c.relative {
			t.Errorf("parseReparse(%x) = %#x, %q, %v, %v; want %#x, %q, %v", c.data, tag, target, relative, err, c.tag, c.target, c.relative)
		}
	}
	long := reparseData(ioReparseTagMountPoint, 0, `\??\C:\x`)
	for _, b := range [][]byte{{1, 2, 3}, reparseData(syscall.IO_REPARSE_TAG_SYMLINK, 1, "x")[:18], long[:len(long)-4]} {
		if _, _, _, err := parseReparse(b); err == nil {
			t.Errorf("parseReparse(%x) took malformed data", b)
		}
	}
}

// TestLinkDest: where a symlink or junction leads, and which targets are
// not on a local drive or volume.
func TestLinkDest(t *testing.T) {
	const symlink, junction = syscall.IO_REPARSE_TAG_SYMLINK, ioReparseTagMountPoint
	link, vlink := `C:\d\link`, `\\?\Volume{0}\d\link`
	for _, c := range []struct {
		path     string
		tag      uint32
		sub      string
		relative bool
		target   string
		local    bool
	}{
		{link, symlink, `..\x`, true, `C:\x`, true},
		{link, symlink, `sub\f`, true, `C:\d\sub\f`, true},
		{link, symlink, `\dir\file`, true, `C:\dir\file`, true},
		{link, symlink, `..\..\..\x`, true, `C:\x`, true},
		{vlink, symlink, `..\x`, true, `\\?\Volume{0}\x`, true},
		{vlink, symlink, `\x`, true, `\\?\Volume{0}\x`, true},
		{link, symlink, `\??\C:\x`, false, `C:\x`, true},
		{link, symlink, `\Device\NamedPipe\x`, false, `\Device\NamedPipe\x`, false},
		{link, junction, `\??\C:\x`, false, `C:\x`, true},
		{link, junction, `\??\Volume{0}\`, false, `\\?\Volume{0}\`, true},
		{link, junction, `\??\UNC\server\share`, false, `\\server\share`, false},
		{link, junction, `\??\pipe\`, false, `\??\pipe\`, false},
		{link, junction, `\??\GLOBALROOT\Device\NamedPipe\`, false, `\??\GLOBALROOT\Device\NamedPipe\`, false},
		{link, junction, `\Device\NamedPipe\`, false, `\Device\NamedPipe\`, false},
		{link, junction, `\GLOBAL??\pipe\`, false, `\GLOBAL??\pipe\`, false},
		{link, junction, `\DosDevices\pipe\`, false, `\DosDevices\pipe\`, false},
		{link, 0x9000001a, "", false, "", false}, // a cloud file: no link
	} {
		target, local, err := linkDest(c.path, c.tag, c.sub, c.relative)
		if err != nil || target != c.target || local != c.local {
			t.Errorf("linkDest(%s, %#x, %s, %v) = %q, %v, %v; want %q, %v", c.path, c.tag, c.sub, c.relative, target, local, err, c.target, c.local)
		}
	}
	// A link of another kind (here a WSL symlink) is not followed.
	if _, _, err := linkDest(link, 0xA000001D, "", false); err == nil {
		t.Error("linkDest followed an unknown kind of link")
	}
	if got := volumeName(vlink); got != `\\?\Volume{0}` {
		t.Errorf("volumeName(%s) = %q", vlink, got)
	}
}

// TestWaitForRechecksLocalPath: wait_for checks for a network or device
// path before each look, not only when the wait starts: a link along the
// path can lead to a share by then. The share is faked as a drive mapped
// to one.
func TestWaitForRechecksLocalPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ready")
	if err := os.WriteFile(path, []byte("ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vol := filepath.VolumeName(dir) + `\`
	real := getDriveType
	var looks atomic.Int32
	getDriveType = func(root string) uint32 {
		// Local when the wait starts, a share from the first look on.
		if strings.EqualFold(root, vol) && looks.Add(1) > 1 {
			return driveRemote
		}
		return real(root)
	}
	t.Cleanup(func() { getDriveType = real })
	cs := connect(t, Config{})
	for _, args := range []map[string]any{
		{"file": path, "timeout": 5},
		{"file": path, "pattern": "ready", "existing": true, "timeout": 5},
	} {
		looks.Store(0)
		fails(t, cs, "wait_for", args, "network (UNC) or device path")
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
