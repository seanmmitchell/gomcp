package tools

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEditFileKeepsCRLF(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "win.txt")
	os.WriteFile(path, []byte("one\r\ntwo\r\n"), 0o644)
	// old_text matches as is (no newline in it); new_text has LF lines.
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "one", "new_text": "one\ninserted"})
	if b, _ := os.ReadFile(path); string(b) != "one\r\ninserted\r\ntwo\r\n" {
		t.Errorf("file = %q", b)
	}
	// An LF file stays LF.
	lf := filepath.Join(t.TempDir(), "unix.txt")
	os.WriteFile(lf, []byte("one\ntwo\n"), 0o644)
	ok(t, cs, "edit_file", map[string]any{"path": lf, "old_text": "one", "new_text": "one\ninserted"})
	if b, _ := os.ReadFile(lf); string(b) != "one\ninserted\ntwo\n" {
		t.Errorf("LF file = %q", b)
	}
}

func TestOctalMode(t *testing.T) {
	for m, want := range map[uint64]fs.FileMode{
		0o644:  0o644,
		0o4755: 0o755 | fs.ModeSetuid,
		0o2775: 0o775 | fs.ModeSetgid,
		0o1777: 0o777 | fs.ModeSticky,
		0o7700: 0o700 | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky,
	} {
		if got := octalMode(m); got != want {
			t.Errorf("octalMode(%04o) = %v, want %v", m, got, want)
		}
		if back := octalMode(m).Perm() | setBits(octalMode(m)); uint64(back) != m {
			t.Errorf("setBits(octalMode(%04o)) = %04o", m, back)
		}
	}
}

func TestFileSearchPatternWhitespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "markers.txt")
	if err := os.WriteFile(path, []byte("DONE\r\n DONE \nDONE"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{})
	for _, literal := range []bool{true, false} {
		args := map[string]any{"path": path, "pattern": " DONE ", "literal": literal}
		contains(t, ok(t, cs, "search_text", args), "3 matches")
		args["match_lead_and_tail_whitespace"] = "auto"
		contains(t, ok(t, cs, "search_text", args), "3 matches")
		args["match_lead_and_tail_whitespace"] = false
		contains(t, ok(t, cs, "search_text", args), "3 matches")
		args["match_lead_and_tail_whitespace"] = true
		contains(t, ok(t, cs, "search_text", args), "1 matches", ":2:  DONE ")
	}
	for expr, want := range map[string]string{
		`DONE\r\n`: "1 matches", `DONE\ `: "1 matches", " ": "1 matches", `\n`: "2 matches",
		" +DONE": "1 matches", "missing| ": "1 matches", " |missing": "1 matches",
	} {
		contains(t, ok(t, cs, "search_text", map[string]any{"path": path, "pattern": expr}), want)
	}
	for _, expr := range []string{" DONE\r\n ", `^DONE\r\n$`} {
		contains(t, ok(t, cs, "wait_for", map[string]any{"file": path, "pattern": expr, "existing": true, "timeout": 1}), "matched: DONE")
	}
}

func TestSearchSymlinkRoot(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	os.MkdirAll(filepath.Join(real, "sub"), 0o755)
	os.WriteFile(filepath.Join(real, "sub", "conf.txt"), []byte("PermitRootLogin no\n"), 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	cs := connect(t, Config{})
	contains(t, ok(t, cs, "find_files", map[string]any{"path": link, "name": "conf*"}),
		filepath.Join(link, "sub", "conf.txt"), "1 found")
	contains(t, ok(t, cs, "search_text", map[string]any{"path": link, "pattern": "PermitRootLogin"}),
		filepath.Join(link, "sub", "conf.txt")+":1: PermitRootLogin no", "1 matches in 1 files")
	// Depth still counts from the root as given.
	contains(t, ok(t, cs, "find_files", map[string]any{"path": link, "max_depth": 1}), filepath.Join(link, "sub"), "1 found")
}

func TestExpandPathWindowsRooted(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("rooted paths without a drive exist only on Windows")
	}
	vol := filepath.VolumeName(home())
	for in, want := range map[string]string{
		`\Windows\System32\drivers\etc\hosts`: vol + `\Windows\System32\drivers\etc\hosts`,
		"/tmp/x":                              vol + `\tmp\x`,
		`/`:                                   vol + `\`,
	} {
		if got := expandPath(in); got != want {
			t.Errorf("expandPath(%q) = %q, want %q", in, got, want)
		}
	}
	// D:foo is relative to the current directory of drive D, not to home.
	if got := expandPath("Z:foo"); filepath.VolumeName(got) != "Z:" || !filepath.IsAbs(got) {
		t.Errorf("expandPath(Z:foo) = %q", got)
	}
}
