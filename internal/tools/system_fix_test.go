package tools

import (
	"context"
	"math"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParsersReviewFixes(t *testing.T) {
	dpkg := packageManagers[0].parse
	for _, status := range []string{"ii ", "hi ", "ri "} { // installed, held, marked for removal
		if p, ok := dpkg(status + "\tdocker-ce\t5:27.0"); !ok || p.name != "docker-ce" {
			t.Errorf("dpkg parse of status %q = %v %v", status, p, ok)
		}
	}
	for _, status := range []string{"rc ", "un ", "iU ", "x"} {
		if _, ok := dpkg(status + "\tgone\t1.0"); ok {
			t.Errorf("dpkg parse accepted status %q", status)
		}
	}
	for in, want := range map[string]int64{"1234": 1234, "16m": 16 << 10, "2g": 2 << 20, "0": 0} {
		if got := rssKiB(in); got != want {
			t.Errorf("rssKiB(%q) = %d, want %d", in, got, want)
		}
	}
	units := parseShowBlocks("Id=ssh.service\nLoadState=loaded\n\nId=ssh.socket\nLoadState=loaded\n")
	if len(units) != 2 || units[0]["Id"] != "ssh.service" || units[1]["Id"] != "ssh.socket" {
		t.Errorf("parseShowBlocks = %v", units)
	}
	if units := parseShowBlocks(""); len(units) != 0 {
		t.Errorf("parseShowBlocks(\"\") = %v", units)
	}
}

func TestInstructionsDisableBash(t *testing.T) {
	h := Host{Hostname: "box", Home: "/home/u"}
	got := Instructions(h, Config{Disabled: []string{"bash"}}, "")
	contains(t, got, "no shell", "write_file and edit_file")
	if strings.Contains(got, "read-only") {
		t.Errorf("--disable bash called read-only: %s", got)
	}
	contains(t, Instructions(h, Config{Disabled: []string{"bash", "write_file", "edit_file"}}, ""), "read-only")
	contains(t, Instructions(h, Config{ReadOnly: true}, ""), "read-only")
}

func TestRunBackgroundChildIsNotATimeout(t *testing.T) {
	if !have("sh") {
		t.Skip("needs sh")
	}
	// The shell exits at once; its background child keeps the output pipe
	// past the 1s deadline, until WaitDelay gives up on it.
	start := time.Now()
	res, err := run(context.Background(), runOpts{Timeout: time.Second}, "sh", "-c", "sleep 6 & echo started")
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || res.ExitCode != 0 || !strings.Contains(res.Output, "started") {
		t.Errorf("run = %+v after %s; want exit 0, not timed out", res, time.Since(start))
	}
	// A command still running at the deadline is a timeout.
	res, err = run(context.Background(), runOpts{Timeout: 500 * time.Millisecond}, "sh", "-c", "sleep 5")
	if err != nil || !res.TimedOut {
		t.Errorf("run of sleep 5 = %+v, %v; want timed out", res, err)
	}
}

func TestBashHugeTimeout(t *testing.T) {
	if runtime.GOOS == "windows" && !have("bash") {
		t.Skip("needs bash")
	}
	cs := connect(t, Config{MaxTimeout: 2 * time.Second})
	got := ok(t, cs, "bash", map[string]any{"command": "sleep 5", "timeout": min(10_000_000_000, math.MaxInt)})
	contains(t, got, "[stopped after 2s timeout")
}

func TestPipeJobInputDoesNotBlock(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	old := pipeInputWait
	pipeInputWait = time.Second
	defer func() { pipeInputWait = old }()
	cs := connect(t, Config{JobBackend: "pipe", Shell: []string{"sh", "-c"}})
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": "sleep 30", "background": true}))
	defer call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL", "remove": true})
	// More than any pipe buffer, to a job that never reads it.
	big := strings.Repeat("x", 1<<20)
	done := make(chan string, 1)
	go func() {
		out, _ := call(t, cs, "job_input", map[string]any{"id": id, "input": big, "wait": 1})
		done <- out
	}()
	select {
	case out := <-done:
		contains(t, out, "did not read its input")
	case <-time.After(15 * time.Second):
		t.Fatal("job_input blocked on a job that does not read stdin")
	}
	// While that input is still pending, more is refused at once.
	fails(t, cs, "job_input", map[string]any{"id": id, "input": "y"}, "earlier input")
}
