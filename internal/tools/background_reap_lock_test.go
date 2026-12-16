package tools

import (
	"github.com/gofrs/flock"
	"io"
	"os"
	"testing"
	"time"
)

func TestBackgroundReapLock(t *testing.T) {
	if os.Getenv("GOMCP_TEST_REAP_CHILD") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	t.Setenv("GOMCP_TEST_REAP_CHILD", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := newJobManager(t.TempDir(), "", "pipe", []string{exe})
	j := jobMeta{ID: 1, Command: "-test.run=^TestBackgroundReapLock$"}
	if err := m.startPipe(&j); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	p := m.pipes[j.ID]
	m.mu.Unlock()
	if p == nil {
		t.Fatal("child exited before stdin closed")
	}
	l := flock.New(m.path(j.ID, ".reap"), flock.SetFlag(os.O_RDONLY))
	defer l.Close()
	if ok, err := l.TryRLock(); ok || err != nil {
		t.Errorf("publication unprotected: locked=%v err=%v", ok, err)
	}
	_ = p.stdin.Close()
	select {
	case <-j.done:
	case <-time.After(20 * time.Second):
		t.Fatal("exit not published")
	}
	if _, ok := m.exitState(j); !ok {
		t.Fatal("missing exit code")
	}
	if ok, err := l.TryRLock(); !ok || err != nil {
		t.Errorf("publication lock not released: %v", err)
	}
}
