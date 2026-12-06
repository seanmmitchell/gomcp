//go:build unix

package tools

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFIFOIsRefused(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "ctl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	cs := connect(t, Config{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		fails(t, cs, "read_file", map[string]any{"path": fifo}, "named pipe")
		fails(t, cs, "wait_for", map[string]any{"file": fifo, "pattern": "x", "timeout": 1}, "named pipe")
		fails(t, cs, "search_text", map[string]any{"path": fifo, "pattern": "x"}, "named pipe")
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a tool blocked opening a FIFO")
	}
}

func TestWriteFileSetuidBits(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	for mode, want := range map[string]fs.FileMode{
		"4755": 0o755 | fs.ModeSetuid,
		"2755": 0o755 | fs.ModeSetgid,
	} {
		path := filepath.Join(dir, "f"+mode)
		ok(t, cs, "write_file", map[string]any{"path": path, "content": "x", "mode": mode})
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky); got != want {
			t.Errorf("mode %s: file has %v, want %v", mode, got, want)
		}
	}
}
