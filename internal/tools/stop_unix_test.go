//go:build unix

package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRunStopTermsFirst(t *testing.T) {
	// The command gets SIGTERM, so it can clean up (and sudo can pass it
	// on), before anything is killed.
	start := time.Now()
	res, err := run(context.Background(), runOpts{Timeout: 500 * time.Millisecond},
		"sh", "-c", `trap 'echo got TERM; exit 3' TERM; sleep 30 & wait`)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || !strings.Contains(res.Output, "got TERM") {
		t.Errorf("run = %+v; want timed out with the trap's output", res)
	}
	if d := time.Since(start); d > killGrace {
		t.Errorf("a command that exits on SIGTERM took %s", d)
	}

	// A plain command still ends at once.
	start = time.Now()
	res, err = run(context.Background(), runOpts{Timeout: 500 * time.Millisecond}, "sleep", "30")
	if err != nil || !res.TimedOut {
		t.Errorf("run of sleep 30 = %+v, %v; want timed out", res, err)
	}
	if d := time.Since(start); d > killGrace {
		t.Errorf("sleep 30 was stopped after %s", d)
	}
}

func TestRunStopKillsWhatIgnoresTerm(t *testing.T) {
	// SIGKILL follows for a command that ignores SIGTERM.
	start := time.Now()
	res, err := run(context.Background(), runOpts{Timeout: 500 * time.Millisecond},
		"sh", "-c", `trap '' TERM; sleep 30`)
	if err != nil || !res.TimedOut {
		t.Fatalf("run = %+v, %v; want timed out", res, err)
	}
	if d := time.Since(start); d < killGrace || d > killGrace+3*time.Second {
		t.Errorf("a command that ignores SIGTERM was stopped after %s, want about %s", d, 500*time.Millisecond+killGrace)
	}

	// Also once the shell is gone: a child that ignores SIGTERM and does
	// not hold the output pipes outlives run, and gets the SIGKILL later.
	res, err = run(context.Background(), runOpts{Timeout: 500 * time.Millisecond},
		"sh", "-c", `(trap '' TERM; exec sleep 30) >/dev/null 2>&1 & echo $!; wait`)
	if err != nil || !res.TimedOut {
		t.Fatalf("run = %+v, %v; want timed out", res, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.Output))
	if err != nil {
		t.Fatalf("no pid in %q", res.Output)
	}
	deadline := time.Now().Add(killGrace + 3*time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d that ignores SIGTERM still runs %s after the stop", pid, killGrace+3*time.Second)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRunStopCancelledCleanExit(t *testing.T) {
	// A cancelled command that exits 0 on SIGTERM returns its output and
	// exit code like any other; exec reports the cancellation instead.
	marker := filepath.Join(t.TempDir(), "trapped")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(marker); err == nil {
				break
			}
		}
		cancel()
	}()
	res, err := run(ctx, runOpts{Timeout: time.Minute}, "sh", "-c",
		`trap 'echo bye; exit 0' TERM; echo hi; : > "$0"; sleep 30 & wait`, marker)
	if err != nil || res.TimedOut || res.ExitCode != 0 || res.Output != "hi\nbye\n" {
		t.Errorf("run = %+v, %v; want the output and exit code 0", res, err)
	}
}

func TestBashStopKeepsOutputOfCleanExit(t *testing.T) {
	// A bash call stopped by a shutdown is recorded with its output, also
	// when the command exits 0 on SIGTERM.
	if !have("bash") {
		t.Skip("bash not installed")
	}
	audit := &memAudit{}
	calls := NewCalls()
	cs := connect(t, Config{Audit: audit, Calls: calls})
	marker := filepath.Join(t.TempDir(), "started")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "bash", Arguments: map[string]any{
			"command": "trap 'exit 0' TERM; echo partial; : > '" + marker + "'; sleep 60 & wait", "timeout": 120}})
	}()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
	}
	if !calls.Wait(15 * time.Second) {
		t.Fatal("the call did not end after Wait cancelled it")
	}
	<-done
	recs := audit.all()
	if len(recs) != 1 || recs[0].OK || !strings.Contains(recs[0].Error, "shutting down") || !strings.Contains(recs[0].Output, "partial") {
		t.Fatalf("audit records = %+v, want one failed bash call stopped by the shutdown, with its output", recs)
	}
}

// needSudo skips the test without passwordless sudo, or as root.
func needSudo(t *testing.T) {
	t.Helper()
	if isRoot() || exec.Command("sudo", "-n", "true").Run() != nil {
		t.Skip("needs passwordless sudo, as a user other than root")
	}
}

// noRootLeft fails the test if a root process whose command line matches
// pattern is still there 2s after a stop, and kills what it finds.
func noRootLeft(t *testing.T, pattern string) {
	t.Helper()
	defer func() {
		// Clean up after a failure: the process is the test's.
		if exec.Command("pgrep", "-f", pattern).Run() == nil {
			_ = exec.Command("sudo", "-n", "pkill", "-f", pattern).Run()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		out, err := exec.Command("pgrep", "-u", "root", "-f", pattern).Output()
		if err != nil {
			return // no such process
		}
		if time.Now().After(deadline) {
			t.Fatalf("a root process outlived the stop: pid %s", strings.TrimSpace(string(out)))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sleepPattern matches the command line `sleep arg` for pgrep -f.
func sleepPattern(arg string) string {
	return "^sleep " + strings.ReplaceAll(arg, ".", `\.`) + "$"
}

func TestRunStopSudo(t *testing.T) {
	// sudo passes SIGTERM on to the command it runs as root; a SIGKILL to
	// the group ends sudo alone and leaves that command running.
	needSudo(t)
	for _, tc := range []struct {
		name, arg string
		timeout   bool
	}{{"plain", "30.2718281", false}, {"under timeout", "30.2718282", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.timeout {
				saved := sudoTimeout
				sudoTimeout = func() bool { return false }
				defer func() { sudoTimeout = saved }()
			} else if !sudoTimeout() {
				t.Skip("sudo cannot run timeout -k here")
			}
			start := time.Now()
			res, err := run(context.Background(), runOpts{Timeout: time.Second, Sudo: true}, "sleep", tc.arg)
			if err != nil || !res.TimedOut {
				t.Errorf("run = %+v, %v; want timed out", res, err)
			}
			if d := time.Since(start); d > time.Second+killGrace {
				t.Errorf("sudo sleep was stopped after %s", d)
			}
			noRootLeft(t, sleepPattern(tc.arg))
		})
	}
}

func TestRunStopSudoTree(t *testing.T) {
	// What the root command started is stopped too: under timeout(1) the
	// SIGTERM that sudo passes on reaches the command's whole group.
	needSudo(t)
	if !sudoTimeout() {
		t.Skip("sudo cannot run timeout -k here")
	}
	const arg = "30.31415"
	start := time.Now()
	res, err := run(context.Background(), runOpts{Timeout: time.Second, Sudo: true}, "sh", "-c", "sleep "+arg+" & wait")
	if err != nil || !res.TimedOut {
		t.Errorf("run = %+v, %v; want timed out", res, err)
	}
	if d := time.Since(start); d > time.Second+killGrace {
		t.Errorf("sudo sh was stopped after %s", d)
	}
	noRootLeft(t, sleepPattern(arg))
}
