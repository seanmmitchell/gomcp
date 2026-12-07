//go:build windows

package tools

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestQuoteArgs passes arguments that MSYS (Git Bash) would glob,
// brace-expand, unquote or read as @file when left bare, or whose
// backslashes it would take for escapes, and checks that each shell gets
// each one as it is.
func TestQuoteArgs(t *testing.T) {
	dir := t.TempDir()
	for _, sh := range []string{"bash", "sh", "dash"} {
		if !have(sh) {
			continue
		}
		for _, a := range []string{
			`*.go`, `{a,b}`, `'q'`, `@go.mod`, `[a-z]*`, `a"b`, `a\"b`, `C:\Users\o'brien\x\env.sh`, `trailing\`,
			`two\\`, `with space`, "two\nlines", ``, `$HOME`, `%PATH%`, `a\\b`, `\\\\server\\share`,
			`printf '%s' 'a\\b'`, `a\'b`, `\"`, `"`, `\`, `C:/Users/x/a\\b`,
		} {
			res, err := run(context.Background(), runOpts{Dir: dir, Timeout: 30 * time.Second, QuoteArgs: true},
				sh, "-c", `printf '%s' "$1"`, sh, a)
			if err != nil {
				t.Fatal(err)
			}
			if res.Output != a {
				t.Errorf("%s: %q arrived as %q", sh, a, res.Output)
			}
		}
	}
}

// A process that has ended but is not yet waited for (as when taskkill /T
// ends a job's tree while a child exits mid-walk, and the job's goroutine
// has not reaped it) makes taskkill fail, and Kill fails with Access is
// denied. The tree has ended all the same: killTree succeeds.
func TestKillTreeEndedProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	pid := cmd.Process.Pid
	for deadline := time.Now().Add(10 * time.Second); processAlive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the process did not exit")
		}
	}
	if err := killTree(pid); err != nil {
		t.Errorf("killTree on an ended process: %v", err)
	}
}

// A running process and what it started are still ended, and reported so.
func TestKillTreeRunning(t *testing.T) {
	pid := otherProcess(t)
	if err := killTree(pid); err != nil {
		t.Fatalf("killTree: %v", err)
	}
	if !processEnded(pid, 5*time.Second) {
		t.Errorf("process %d is still running", pid)
	}
}
