package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
	data, st, err := readRegular(path, 0, maxEditSize)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("one, changed\n"), 0o644)
	if _, err := saveFile(ctx, path, path, []byte("two\n"), writeOpts{expect: st, orig: data}); err == nil || !strings.Contains(err.Error(), "changed after it was read") {
		t.Errorf("in-place change: err = %v", err)
	}
	// Changed in place to the same size, and its time set back: only its
	// content tells.
	data, st, _ = readRegular(path, 0, maxEditSize)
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
	data, st, _ = readRegular(path, 0, maxEditSize)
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
	data, st, _ = readRegular(path, 0, maxEditSize)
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
	out := ok(t, cs, "search_text", map[string]any{"path": path, "pattern": "match", "max_results": 1_000_000_000_000})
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
	out := ok(t, cs, "find_files", map[string]any{"path": dir, "limit": 1_000_000_000_000})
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
	fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "x"}, "search_text reads files up to 32M")
}
