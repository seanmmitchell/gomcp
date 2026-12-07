package tools

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// onlyFiles fails the test unless dir holds exactly names: a write must
// not leave temporary files behind.
func onlyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Errorf("%s holds %v, want %v", dir, got, names)
	}
}

func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sameFile fails the test unless path is still the file was.
func sameFile(t *testing.T, path string, was os.FileInfo) {
	t.Helper()
	now, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(was, now) {
		t.Errorf("%s is another file now: it was not written in place", path)
	}
}

func TestWriteFileInPlace(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new file\n"})
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"write_file", map[string]any{"path": path, "content": "overwritten\n"}, "overwritten\n"},
		{"write_file", map[string]any{"path": path, "content": "more\n", "append": true}, "overwritten\nmore\n"},
		{"edit_file", map[string]any{"path": path, "old_text": "more", "new_text": "edited, and longer"}, "overwritten\nedited, and longer\n"},
		{"edit_file", map[string]any{"path": path, "old_text": "overwritten\n", "new_text": ""}, "edited, and longer\n"},
		{"write_file", map[string]any{"path": path, "content": "short\n"}, "short\n"},
		{"write_file", map[string]any{"path": path, "content": ""}, ""},
	} {
		ok(t, cs, c.tool, c.args)
		if got := readString(t, path); got != c.want {
			t.Errorf("%s %v: file = %q, want %q", c.tool, c.args, got, c.want)
		}
		sameFile(t, path, st)
	}
	onlyFiles(t, dir, "conf")
}

func TestWriteFileThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.conf")
	os.WriteFile(real, []byte("old\n"), 0o644)
	link := filepath.Join(dir, "link.conf")
	if err := os.Symlink("real.conf", link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	cs := connect(t, Config{})
	contains(t, ok(t, cs, "write_file", map[string]any{"path": link, "content": "new\n"}), "a symlink to "+real)
	ok(t, cs, "edit_file", map[string]any{"path": link, "old_text": "new", "new_text": "edited"})
	if got := readString(t, real); got != "edited\n" {
		t.Errorf("target = %q", got)
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is no longer a link: %v %v", st, err)
	}
	onlyFiles(t, dir, "link.conf", "real.conf")
}

// Writing in place keeps what makes the file the same file: other names
// of it (hard links), and descriptors other programs hold, see the new
// content.
func TestWriteFileKeepsIdentity(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(path, []byte("one\n"), 0o644)
	if err := os.Link(path, other); err != nil {
		t.Skipf("cannot create a hard link here: %v", err)
	}
	st, _ := os.Stat(path)
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	// A daemon's log, open for appending.
	logger, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()

	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "two, longer\n"})
	ok(t, cs, "edit_file", map[string]any{"path": other, "old_text": "two", "new_text": "three"})
	if x, y := readString(t, path), readString(t, other); x != "three, longer\n" || y != x {
		t.Errorf("a = %q, b = %q", x, y)
	}
	buf := make([]byte, 64)
	if n, _ := reader.ReadAt(buf, 0); string(buf[:n]) != "three, longer\n" {
		t.Errorf("an open reader sees %q", buf[:n])
	}
	// Emptying the log empties the file the daemon writes to.
	ok(t, cs, "write_file", map[string]any{"path": path, "content": ""})
	logger.WriteString("logged\n")
	if got := readString(t, path); got != "logged\n" {
		t.Errorf("the log holds %q", got)
	}
	sameFile(t, path, st)
	sameFile(t, other, st)
	onlyFiles(t, dir, "a", "b")
}

func TestSaveFileRefusesChangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("one\n"), 0o644)
	ctx := context.Background()

	// Rewritten since it was read.
	data, st, err := readRegular(ctx, path, 0, maxEditSize, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("one, changed\n"), 0o644)
	if _, err := saveFile(ctx, path, path, []byte("two\n"), writeOpts{expect: st, orig: data}); err == nil || !strings.Contains(err.Error(), "changed after it was read") {
		t.Errorf("in-place change: err = %v", err)
	}
	// Changed in place to the same size, and its time set back: only its
	// content tells.
	data, st, _ = readRegular(ctx, path, 0, maxEditSize, nil)
	f, _ := os.OpenFile(path, os.O_WRONLY, 0)
	f.WriteAt([]byte("ONE"), 0)
	f.Close()
	os.Chtimes(path, st.ModTime(), st.ModTime())
	if _, err := saveFile(ctx, path, path, []byte("two\n"), writeOpts{expect: st, orig: data}); err == nil || !strings.Contains(err.Error(), "changed after it was read") {
		t.Errorf("same size and time: err = %v", err)
	}
	if got := readString(t, path); got != "ONE, changed\n" {
		t.Errorf("file = %q", got)
	}
	// Replaced by another file of the same size and time.
	data, st, _ = readRegular(ctx, path, 0, maxEditSize, nil)
	other := path + ".other"
	os.WriteFile(other, []byte("one, CHANGED\n"), 0o644)
	os.Chtimes(other, st.ModTime(), st.ModTime())
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	if _, err := saveFile(ctx, path, path, []byte("two\n"), writeOpts{expect: st, orig: data}); err == nil || !strings.Contains(err.Error(), "changed after it was read") {
		t.Errorf("replaced file: err = %v", err)
	}
	if got := readString(t, path); got != "one, CHANGED\n" {
		t.Errorf("file = %q", got)
	}
	// Removed.
	data, st, _ = readRegular(ctx, path, 0, maxEditSize, nil)
	os.Remove(path)
	if _, err := saveFile(ctx, path, path, []byte("two\n"), writeOpts{expect: st, orig: data}); err == nil {
		t.Error("a removed file was written again")
	}
}

// errInjected is the error failingWriter injects.
var errInjected = errors.New("no space left on device (injected)")

// failingWriter makes the writes to a file fail, as a full disk or an I/O
// error would: WriteAt writes allow bytes in all, then fails, and counts
// what it wrote, as fileWriter's WriteAt does; Truncate and Sync fail if
// set. Once one has failed, all work, unless again is set. onWrite, if
// set, runs before each WriteAt.
type failingWriter struct {
	fileWriter
	allow          int64
	truncate, sync bool
	again          bool
	failed         bool
	onWrite        func()
}

func (w *failingWriter) fail() bool {
	if w.failed && !w.again {
		return false
	}
	w.failed = true
	return true
}

func (w *failingWriter) WriteAt(b []byte, off int64) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
	if int64(len(b)) <= w.allow || w.failed && !w.again {
		w.allow -= int64(len(b))
		return w.fileWriter.WriteAt(b, off)
	}
	n, err := w.fileWriter.WriteAt(b[:max(w.allow, 0)], off)
	w.allow, w.failed = 0, true
	if err == nil {
		err = errInjected
	}
	return n, err
}

func (w *failingWriter) Truncate(size int64) error {
	if w.truncate && w.fail() {
		return errInjected
	}
	return w.fileWriter.Truncate(size)
}

func (w *failingWriter) Sync() error {
	if w.sync && w.fail() {
		return errInjected
	}
	return w.fileWriter.Sync()
}

// failWrites makes the writes of write_file and edit_file fail as w says,
// for the rest of the test.
func failWrites(t *testing.T, w failingWriter) {
	was := writerOf
	t.Cleanup(func() { writerOf = was })
	writerOf = func(f *os.File) fileWriter {
		fw := w
		fw.fileWriter = seekWriter{f}
		return &fw
	}
}

const unlimited = 1 << 62

// A write that fails part way leaves the old content: content that needs
// new space fails before any old byte changes, and old bytes that were
// overwritten are put back.
func TestWriteFailureKeepsFile(t *testing.T) {
	const old = "one\ntwo\nthree\n"
	longer := strings.Repeat("a longer line\n", 4)
	for _, c := range []struct {
		name string
		w    failingWriter
		tool string
		args map[string]any
		want string
	}{
		{"growth fails", failingWriter{allow: 0}, "write_file", map[string]any{"content": longer}, "the file was not changed"},
		{"edit grows", failingWriter{allow: 3}, "edit_file", map[string]any{"old_text": "two", "new_text": longer}, "the file was not changed"},
		{"overwrite fails at once", failingWriter{allow: 0}, "write_file", map[string]any{"content": "ONE\n"}, "the file was not changed"},
		{"overwrite fails", failingWriter{allow: 3}, "write_file", map[string]any{"content": "ONE\nTWO\n"}, "the old content was put back"},
		{"edit overwrite fails", failingWriter{allow: 3}, "edit_file", map[string]any{"old_text": "two", "new_text": "2"}, "the old content was put back"},
		{"cut fails", failingWriter{allow: unlimited, truncate: true}, "write_file", map[string]any{"content": "x\n"}, "the old content was put back"},
		{"sync fails after the cut", failingWriter{allow: unlimited, sync: true}, "write_file", map[string]any{"content": "x\n"}, "the old content was put back"},
		{"sync fails after growth", failingWriter{allow: unlimited, sync: true}, "write_file", map[string]any{"content": longer}, "the old content was put back"},
		{"sync fails, same content", failingWriter{allow: unlimited, sync: true}, "write_file", map[string]any{"content": old}, "the old content was put back"},
		{"mode", failingWriter{allow: 3}, "write_file", map[string]any{"content": "ONE\n", "mode": "0600"}, "the old content was put back"},
		{"putting back fails", failingWriter{allow: 3, again: true}, "write_file", map[string]any{"content": "ONE\nTWO\n"}, "the old content could not be put back"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "conf")
			os.WriteFile(path, []byte(old), 0o644)
			os.Chmod(path, 0o644)
			st, _ := os.Stat(path)
			cs := connect(t, Config{})
			failWrites(t, c.w)
			c.args["path"] = path
			fails(t, cs, c.tool, c.args, c.want)
			if got := readString(t, path); got != old && !c.w.again {
				t.Errorf("file = %q", got)
			}
			now, _ := os.Stat(path)
			if runtime.GOOS != "windows" && now.Mode() != st.Mode() {
				t.Errorf("mode %v became %v", st.Mode(), now.Mode())
			}
			sameFile(t, path, st)
			onlyFiles(t, dir, "conf")
		})
	}
}

// A new file whose write fails is not left behind.
func TestWriteFailureRemovesNewFile(t *testing.T) {
	dir := t.TempDir()
	cs := connect(t, Config{})
	failWrites(t, failingWriter{allow: 2})
	fails(t, cs, "write_file", map[string]any{"path": filepath.Join(dir, "new"), "content": "content\n"}, "the new file was removed")
	failWrites(t, failingWriter{allow: unlimited, sync: true})
	fails(t, cs, "write_file", map[string]any{"path": filepath.Join(dir, "new"), "content": "content\n", "mode": "0600"}, "the new file was removed")
	onlyFiles(t, dir)
}

// rewrite cannot put back what it did not keep: the old content of a file
// it could not read, or a large part cut off. It says so.
func TestRewriteWithoutOldContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	const old = "0123456789"
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reset := func() {
		f.Truncate(0)
		f.WriteAt([]byte(old), 0)
	}
	for _, c := range []struct {
		name string
		w    failingWriter
		data string
		s    saved
		want []string
		kept bool
	}{
		{"unknown, growth fails", failingWriter{allow: 0}, "longer than the old content", saved{size: 10}, []string{"the file was not changed"}, true},
		{"unknown, overwrite fails", failingWriter{allow: 2}, "abcde", saved{size: 10}, []string{"could not be read beforehand", "the file may be damaged"}, false},
		{"unknown, overwrite fails at once", failingWriter{allow: 0}, "abcde", saved{size: 10}, []string{"the file was not changed"}, true},
		{"cut part not kept", failingWriter{allow: unlimited, sync: true}, "ab", saved{size: 10, old: []byte("01"), known: true}, []string{"too large to keep", "the file may be damaged"}, false},
		{"not cut yet", failingWriter{allow: unlimited, truncate: true}, "ab", saved{size: 10, old: []byte("01"), known: true}, []string{"the old content was put back"}, true},
		// Only what was overwritten is put back: here the first 3 bytes.
		{"part overwritten", failingWriter{allow: 3}, "abcdefgh", saved{size: 10, old: []byte("012"), known: true}, []string{"the old content was put back"}, true},
	} {
		reset()
		w := c.w
		w.fileWriter = seekWriter{f}
		kept, err := rewrite(&w, path, []byte(c.data), c.s)
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		contains(t, err.Error(), c.want...)
		if kept != c.kept {
			t.Errorf("%s: kept = %v", c.name, kept)
		}
		if got := readString(t, path); c.kept && got != old {
			t.Errorf("%s: file = %q", c.name, got)
		}
	}
}

// A file that goes away just before rewriteFile opens it is not made
// again: on Linux the open (with O_CREAT) makes an empty file, which is
// removed. One that took its place is another matter: write_file writes
// it, edit_file refuses.
func TestRewriteFileGone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	os.WriteFile(path, []byte("old\n"), 0o644)
	was, _ := os.Lstat(path)
	os.Remove(path)
	for _, o := range []writeOpts{{perm: 0o644}, {expect: was, orig: []byte("old\n")}} {
		_, err := rewriteFile(context.Background(), path, path, was, []byte("new\n"), o)
		if err == nil || !strings.Contains(err.Error(), "replaced or moved") {
			t.Errorf("err = %v", err)
		}
		onlyFiles(t, dir)
	}
	os.WriteFile(path, nil, 0o600)
	if _, err := rewriteFile(context.Background(), path, path, was, []byte("new\n"), writeOpts{expect: was, orig: []byte("old\n")}); err == nil || !strings.Contains(err.Error(), "changed after it was read") {
		t.Errorf("edit_file of another file: err = %v", err)
	}
	if _, err := rewriteFile(context.Background(), path, path, was, []byte("new\n"), writeOpts{perm: 0o644}); err != nil {
		t.Errorf("write_file of another file: %v", err)
	}
	if got := readString(t, path); got != "new\n" {
		t.Errorf("file = %q", got)
	}
}

func TestEditFileConcurrent(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "list")
	os.WriteFile(path, []byte("END\n"), 0o644)
	const n = 20
	errs := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "edit_file", Arguments: map[string]any{
				"path": path, "old_text": "END\n", "new_text": fmt.Sprintf("line %d\nEND\n", i)}})
			switch {
			case err != nil:
				errs[i] = err.Error()
			case res.IsError:
				errs[i] = "?"
				if len(res.Content) > 0 {
					if tc, ok := res.Content[0].(*mcp.TextContent); ok {
						errs[i] = tc.Text
					}
				}
			}
		}()
	}
	wg.Wait()
	got := readString(t, path)
	for i, e := range errs {
		if e != "" {
			t.Errorf("edit %d failed: %s", i, e)
		} else if !strings.Contains(got, fmt.Sprintf("line %d\n", i)) {
			t.Errorf("edit %d was lost", i)
		}
	}
}

// A write that waits for another one on the same file gives up when its
// call is cancelled, so a write stuck on a hung file system does not hold
// up later calls for good.
func TestWriteWaitIsCancellable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("old\n"), 0o644)
	unlock, err := lockPath(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	for tool, run := range map[string]func(context.Context) (string, error){
		"write_file": func(ctx context.Context) (string, error) {
			return r.writeFile(ctx, writeIn{Path: path, Content: "new\n"})
		},
		"edit_file": func(ctx context.Context) (string, error) {
			return r.editFile(ctx, editIn{Path: path, OldText: "old", NewText: "new"})
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		done := make(chan error, 1)
		go func() {
			_, err := run(ctx)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: err = %v", tool, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s still waits for the lock after its call ended", tool)
		}
		cancel()
	}
	if got := readString(t, path); got != "old\n" {
		t.Errorf("file = %q", got)
	}
}

func TestEditFileBoundsReplaceAll(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "a")
	os.WriteFile(path, []byte(strings.Repeat("a", 1<<20)), 0o644)
	// 1 MiB of matches, each made 100 bytes: 100 MiB.
	fails(t, cs, "edit_file", map[string]any{"path": path, "old_text": "a", "new_text": strings.Repeat("b", 100), "replace_all": true, "dry_run": true},
		"edit_file handles files up to 64M")
	if st, _ := os.Stat(path); st.Size() != 1<<20 {
		t.Errorf("size = %d", st.Size())
	}
}

func TestWriteFileRefusesDirectory(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	fails(t, cs, "write_file", map[string]any{"path": dir, "content": "x"}, "is a directory")
	fails(t, cs, "edit_file", map[string]any{"path": dir, "old_text": "x", "new_text": "y"}, "is a directory")
}

func TestSearchTextStopsWhenOutputIsFull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.log")
	os.WriteFile(path, []byte(strings.Repeat("match this line\n", 5000)), 0o644)
	cs := connect(t, Config{MaxOutput: 2000})
	out := ok(t, cs, "search_text", map[string]any{"path": path, "pattern": "match", "max_results": 2_000_000_000})
	contains(t, out, "when the output was full")
	if len(out) > 2000 || strings.Contains(out, "elided") {
		t.Errorf("%d bytes, clipped: %q", len(out), out)
	}
	// The same over a directory walk.
	contains(t, ok(t, cs, "search_text", map[string]any{"path": dir, "pattern": "match"}), "when the output was full")
}

// At the cap on max_results, the note does not ask for more.
func TestSearchTextAtMostResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	os.WriteFile(path, []byte(strings.Repeat("x\n", maxSearchResults+1)), 0o644)
	cs := connect(t, Config{MaxOutput: 64 << 20})
	out := ok(t, cs, "search_text", map[string]any{"path": path, "pattern": "x", "max_results": 1_000_000})
	contains(t, out, "[stopped at 100000 matches; narrow path, glob or pattern]")
	contains(t, ok(t, cs, "search_text", map[string]any{"path": path, "pattern": "x", "max_results": 10}),
		"[stopped at 10 matches; narrow path, glob or pattern, or raise max_results]")
}

func TestFindFilesStopsWhenOutputIsFull(t *testing.T) {
	dir := t.TempDir()
	for i := range 300 {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-with-a-longish-name-%03d.txt", i)), nil, 0o644)
	}
	cs := connect(t, Config{MaxOutput: 2000})
	out := ok(t, cs, "find_files", map[string]any{"path": dir, "limit": 2_000_000_000})
	contains(t, out, "when the output was full")
	if len(out) > 2000 || strings.Contains(out, "elided") {
		t.Errorf("%d bytes, clipped: %q", len(out), out)
	}
}

func TestSearchTextCancelledInOneFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.log")
	os.WriteFile(path, []byte(strings.Repeat("nothing to see here\n", 200_000)), 0o644)
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out, err := r.searchText(ctx, searchIn{Pattern: "absent", Path: path}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled search returned %q, %v", out, err)
	}
	if out, err := r.readFile(ctx, readIn{Path: path}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled read returned %d bytes, %v", len(out), err)
	}
}

func TestSearchTextRefusesLargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(maxSearchFileSize + 1) // sparse where the file system allows
	f.Close()
	cs := connect(t, Config{})
	fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "x"}, "search_text reads files up to 32M: use bash with grep")
	// A server without bash points to read_file instead.
	cs = connect(t, Config{ReadOnly: true})
	fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "x"}, "search_text reads files up to 32M: read it with read_file")
	desc := toolDescription(t, cs, "search_text")
	contains(t, desc, "refused (read it with read_file")
	lacks(t, desc, "bash")
}

// Each file has its own lock: a write that holds one (stuck in the kernel,
// say) does not hold up writes to other files, not even one that shared a
// lock with it when there were 64, picked by a hash of the path.
func TestWriteLockIsPerFile(t *testing.T) {
	dir := t.TempDir()
	bucket := func(p string) uint32 {
		h := fnv.New32a()
		h.Write([]byte(strings.ToLower(p)))
		return h.Sum32() % 64
	}
	seen := map[uint32]string{}
	var a, b string
	for i := 0; b == ""; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%d", i))
		if q, ok := seen[bucket(p)]; ok {
			a, b = q, p
		}
		seen[bucket(p)] = p
	}
	unlock, err := lockPath(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.writeFile(ctx, writeIn{Path: b, Content: "b\n"}); err != nil {
		t.Errorf("write_file %s waits for the lock of %s: %v", b, a, err)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	if _, err := lockPath(short, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the lock of %s was taken twice: %v", a, err)
	}
	// Names that differ in case only can be one file (a case-insensitive
	// mount), on any system: they share a lock.
	short, cancelShort = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	if _, err := lockPath(short, strings.ToUpper(a)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the lock of %s was taken by another case of its name: %v", a, err)
	}
	unlock()
	pathLocks.Lock()
	defer pathLocks.Unlock()
	for _, p := range []string{a, b, strings.ToLower(a), strings.ToLower(b)} {
		if pathLocks.m[p] != nil {
			t.Errorf("the lock of %s is left with no call holding it", p)
		}
	}
}

// refusingWriter refuses every write, as a FUSE file system does that takes
// only a file opened with O_TRUNC and written from the start, and every
// truncate too if cut is set.
type refusingWriter struct {
	fileWriter
	err error
	cut bool
}

func (w refusingWriter) WriteAt([]byte, int64) (int, error) { return 0, w.err }

func (w refusingWriter) Truncate(size int64) error {
	if w.cut {
		return w.err
	}
	return w.fileWriter.Truncate(size)
}

// A file on FUSE that refuses to be written in place before any old byte
// changes is opened with O_TRUNC and written at once, keeping its mode;
// elsewhere such a failure stays one. A write that wrote nothing has
// nothing to cut off, so a file system that refuses truncates too (cut)
// does not matter.
func TestWriteFuseTruncates(t *testing.T) {
	wasFuse, wasWriter := onFuse, writerOf
	t.Cleanup(func() { onFuse, writerOf = wasFuse, wasWriter })
	const old = "one\ntwo\nthree\n"
	cs := connect(t, Config{})
	for _, fuse := range []bool{false, true} {
		onFuse = func(string, *os.File) bool { return fuse }
		for _, w := range []refusingWriter{{err: syscall.EBADF}, {err: syscall.ESPIPE}, {err: syscall.EPERM}, {err: syscall.EBADF, cut: true}} {
			writerOf = func(f *os.File) fileWriter { w.fileWriter = seekWriter{f}; return w }
			for _, c := range []struct {
				tool string
				args map[string]any
				want string
			}{
				{"write_file", map[string]any{"content": "a longer content than the old one\n"}, "a longer content than the old one\n"},
				{"write_file", map[string]any{"content": "x\n"}, "x\n"},
				{"write_file", map[string]any{"content": "x\n", "mode": "0600"}, "x\n"},
				{"edit_file", map[string]any{"old_text": "two", "new_text": "2"}, "one\n2\nthree\n"},
			} {
				name := fmt.Sprintf("fuse=%v %v cut=%v %s %v", fuse, w.err, w.cut, c.tool, c.args)
				path := filepath.Join(t.TempDir(), "f")
				os.WriteFile(path, []byte(old), 0o640)
				os.Chmod(path, 0o640)
				st, _ := os.Stat(path)
				c.args["path"] = path
				if !fuse {
					fails(t, cs, c.tool, c.args, "the file was not changed")
					if got := readString(t, path); got != old {
						t.Errorf("%s: file = %q", name, got)
					}
					continue
				}
				ok(t, cs, c.tool, c.args)
				if got := readString(t, path); got != c.want {
					t.Errorf("%s: file = %q", name, got)
				}
				sameFile(t, path, st)
				want := fs.FileMode(0o640)
				if c.args["mode"] != nil {
					want = 0o600
				}
				if now, _ := os.Stat(path); runtime.GOOS != "windows" && now.Mode().Perm() != want {
					t.Errorf("%s: mode %v", name, now.Mode())
				}
			}
		}
	}
}

// readFailer fails every read with err.
type readFailer struct{ err error }

func (r readFailer) ReadAt([]byte, int64) (int, error) { return 0, r.err }

// A FUSE file system can refuse the in-place write as the file opens, or as
// its old content is read, too: the file is then written with O_TRUNC as
// well. An open that EACCES refuses (no permission, or
// fs.protected_regular) is not got around that way.
func TestWriteFuseTruncatesAfterOpenOrRead(t *testing.T) {
	wasFuse, wasOpen, wasReader := onFuse, openInPlace, readerOf
	t.Cleanup(func() { onFuse, openInPlace, readerOf = wasFuse, wasOpen, wasReader })
	onFuse = func(string, *os.File) bool { return true }
	const old = "one\ntwo\nthree\n"
	cs := connect(t, Config{})
	for _, c := range []struct {
		name  string
		errno syscall.Errno
		open  bool // the open fails, else the read
		ok    bool
	}{
		{"open EPERM", syscall.EPERM, true, true},
		{"open EIO", syscall.EIO, true, true},
		{"open ENOTSUP", syscall.ENOTSUP, true, true},
		{"open EACCES", syscall.EACCES, true, false},
		{"read EINVAL", syscall.EINVAL, false, true},
		{"read EPERM", syscall.EPERM, false, true},
		// A FUSE file system that writes in place (sshfs, gocryptfs)
		// fails a read so: that is no refusal to write in place.
		{"read EIO", syscall.EIO, false, false},
	} {
		openInPlace, readerOf = wasOpen, wasReader
		if c.open {
			openInPlace = func(_ context.Context, path string, _ int, _ fs.FileMode) (*os.File, fs.FileInfo, error) {
				return nil, nil, &fs.PathError{Op: "open", Path: path, Err: c.errno}
			}
		} else {
			readerOf = func(*os.File) io.ReaderAt { return readFailer{c.errno} }
		}
		for _, args := range []map[string]any{
			{"content": "x\n"},
			{"old_text": "two", "new_text": "2"},
		} {
			tool, want := "write_file", "x\n"
			if args["old_text"] != nil {
				tool, want = "edit_file", "one\n2\nthree\n"
			}
			path := filepath.Join(t.TempDir(), "f")
			os.WriteFile(path, []byte(old), 0o644)
			st, _ := os.Stat(path)
			args["path"] = path
			if !c.ok {
				fails(t, cs, tool, args, c.errno.Error())
				want = old
			} else {
				ok(t, cs, tool, args)
			}
			if got := readString(t, path); got != want {
				t.Errorf("%s %s: file = %q", c.name, tool, got)
			}
			sameFile(t, path, st)
		}
	}
}

// partialWriter writes the first half of what it is given, then fails with
// err.
type partialWriter struct {
	fileWriter
	err error
}

func (w partialWriter) WriteAt(b []byte, off int64) (int, error) {
	n, err := w.fileWriter.WriteAt(b[:len(b)/2], off)
	if err == nil {
		err = w.err
	}
	return n, err
}

// A file system that wrote part of the content in place takes in-place
// writes, so a refusal after that is a failure, written with O_TRUNC
// neither on FUSE nor elsewhere: the error is the write's, not one of the
// checks the O_TRUNC write makes (the cut-off part changed the file's
// modification time, which edit_file's check would take for a change by
// someone else).
func TestWriteFuseNotAfterPartialWrite(t *testing.T) {
	wasFuse, wasWriter := onFuse, writerOf
	t.Cleanup(func() { onFuse, writerOf = wasFuse, wasWriter })
	writerOf = func(f *os.File) fileWriter { return partialWriter{seekWriter{f}, syscall.EBADF} }
	const old = "one\ntwo\nthree\n"
	longer := strings.Repeat("a longer line\n", 4)
	cs := connect(t, Config{})
	for _, fuse := range []bool{false, true} {
		onFuse = func(string, *os.File) bool { return fuse }
		for _, args := range []map[string]any{
			{"content": longer},
			{"old_text": "two", "new_text": longer},
		} {
			tool := "write_file"
			if args["old_text"] != nil {
				tool = "edit_file"
			}
			path := filepath.Join(t.TempDir(), "f")
			os.WriteFile(path, []byte(old), 0o644)
			// An old modification time, which the write past the end and
			// its cutting off are sure to change.
			os.Chtimes(path, time.Unix(1_000_000, 0), time.Unix(1_000_000, 0))
			st, _ := os.Stat(path)
			args["path"] = path
			fails(t, cs, tool, args, syscall.EBADF.Error()+"; the file was not changed")
			if got := readString(t, path); got != old {
				t.Errorf("fuse=%v %s: file = %q", fuse, tool, got)
			}
			sameFile(t, path, st)
		}
	}
}

// cancellingWriter cancels the call's context, then refuses the write.
type cancellingWriter struct {
	fileWriter
	cancel context.CancelFunc
}

func (w cancellingWriter) WriteAt([]byte, int64) (int, error) {
	w.cancel()
	return 0, syscall.EBADF
}

// Off FUSE a write refused in place fails with its own error, which no
// step of the O_TRUNC fallback (here the check that the call is still
// live) puts another in place of.
func TestWriteRefusedOffFuseKeepsError(t *testing.T) {
	wasFuse, wasWriter := onFuse, writerOf
	t.Cleanup(func() { onFuse, writerOf = wasFuse, wasWriter })
	onFuse = func(string, *os.File) bool { return false }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writerOf = func(f *os.File) fileWriter { return cancellingWriter{seekWriter{f}, cancel} }
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("old\n"), 0o644)
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	_, err := r.writeFile(ctx, writeIn{Path: path, Content: "new\n"})
	if err == nil || !errors.Is(err, syscall.EBADF) || !errors.Is(err, errUnchanged) {
		t.Errorf("err = %v", err)
	}
	if got := readString(t, path); got != "old\n" {
		t.Errorf("file = %q", got)
	}
}

// The opens of one write_file or edit_file call share one wait for a lease
// holder (see TestWriteLeaseWaitIsPerCall): edit_file opens the file twice.
func TestWriteLeaseWaitIsShared(t *testing.T) {
	wasOpen := openInPlace
	t.Cleanup(func() { openInPlace = wasOpen })
	var shared []bool
	openInPlace = func(ctx context.Context, path string, flag int, perm fs.FileMode) (*os.File, fs.FileInfo, error) {
		_, ok := ctx.Value(leaseEndKey{}).(*time.Time)
		shared = append(shared, ok)
		return wasOpen(ctx, path, flag, perm)
	}
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("old\n"), 0o644)
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	if fmt.Sprint(shared) != "[true true]" {
		t.Errorf("the opens had a call's lease wait: %v", shared)
	}
}
