package tools

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// waitEnded waits until the job has ended and returns its final state.
func waitEnded(t *testing.T, m *jobManager, j jobMeta) jobState {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		st := m.state(context.Background(), j)
		if !st.Running && !st.Unknown {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %d did not end: %+v", j.ID, st)
		}
	}
}

func TestSignalName(t *testing.T) {
	for in, want := range map[string]string{
		"":       "a signal",
		"9":      "SIGKILL",
		"15":     "SIGTERM",
		"kill":   "SIGKILL",
		"SIGHUP": "SIGHUP",
		"99":     "signal 99",
		"10":     "signal 10", // USR1 on x86 Linux, BUS on MIPS Linux and the BSDs
	} {
		if got := signalName(in); got != want {
			t.Errorf("signalName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A tmux job that handles TERM shuts down cleanly on job_kill: it is not hung
// up halfway through, and its own exit code is reported.
func TestTmuxJobGracefulTerm(t *testing.T) {
	m, _ := tmuxManager(t, "graceful")
	ctx := context.Background()
	j := startJob(t, m, `trap 'echo shutting-down; sleep 1; echo clean-exit; exit 0' TERM; echo ready; while :; do sleep 0.2; done`, t.TempDir())
	waitFileHas(t, m.path(j.ID, ".log"), "ready")
	msg, err := m.kill(ctx, j, "TERM", false)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, msg, "now exited 0")
	zero := int64(0)
	out, err := m.output(ctx, j, outputOpts{Offset: &zero, Max: 10000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "exited 0", "shutting-down", "clean-exit")
}

// Signals a tmux job handles (TERM to finish its work first, HUP to reload,
// USR1 to report) leave it running, and it must be reported running, not
// ended: job_kill could not stop it any more, and remove would leave it
// running untracked.
func TestTmuxJobHandledSignals(t *testing.T) {
	m, _ := tmuxManager(t, "handled")
	ctx := context.Background()
	j := startJob(t, m, `for s in TERM HUP USR1; do trap "echo got-$s" $s; done; echo ready; while :; do sleep 0.2; done`, t.TempDir())
	waitFileHas(t, m.path(j.ID, ".log"), "ready")
	for _, sig := range []string{"TERM", "HUP", "USR1"} {
		// With remove: a job still running must not be removed.
		remove := sig == "TERM"
		began := time.Now()
		msg, err := m.kill(ctx, j, sig, remove)
		if remove != (err != nil) {
			t.Fatalf("job_kill %s (remove %v): %v", sig, remove, err)
		}
		contains(t, msg, "sent SIG"+sig, "now running")
		// USR1 is not expected to end the job: no waiting for it to.
		if took := time.Since(began); sig == "USR1" && took > 2*time.Second {
			t.Errorf("job_kill USR1 took %s", took)
		}
		if hint := strings.Contains(msg, "try signal KILL"); hint != (sig != "USR1") {
			t.Errorf("job_kill %s: %q", sig, msg)
		}
		waitFileHas(t, m.path(j.ID, ".log"), "got-"+sig)
		if st := m.state(ctx, j); !st.Running {
			t.Fatalf("after SIG%s: %+v, want running", sig, st)
		}
	}
	msg, err := m.kill(ctx, j, "KILL", true)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, msg, "now ended (killed by ", "removed")
	if !strings.Contains(msg, "SIGKILL") && !strings.Contains(msg, "a signal") {
		t.Errorf("job_kill KILL: %q, want SIGKILL (or a signal, before tmux 3.3)", msg)
	}
	if processAlive(j.PID) {
		t.Error("the job still runs after KILL")
	}
}

// C-c reaches a tmux job as it would at a terminal: a job that handles it and
// later exits on its own reports its exit code, not a signal.
func TestTmuxJobCtrlC(t *testing.T) {
	m, _ := tmuxManager(t, "ctrlc")
	ctx := context.Background()
	cwd := t.TempDir()
	j := startJob(t, m, `trap 'echo got-int' INT; echo ready; while [ ! -e gate ]; do sleep 0.1; done; exit 5`, cwd)
	logPath := m.path(j.ID, ".log")
	waitFileHas(t, logPath, "ready")
	if err := m.input(ctx, j, "", false, []string{"C-c"}); err != nil {
		t.Fatal(err)
	}
	waitFileHas(t, logPath, "got-int")
	if st := m.state(ctx, j); !st.Running {
		t.Fatalf("after C-c: %+v, want running", st)
	}
	if err := os.WriteFile(filepath.Join(cwd, "gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := waitEnded(t, m, j); st.Exit == nil || *st.Exit != 5 {
		t.Fatalf("state %+v, want exited 5", st)
	}
}

// A tmux job that job_kill's TERM ends has its exit status recorded, as the
// shell reports it (128+15), and keeps it once its session is gone.
func TestTmuxJobTermExitCode(t *testing.T) {
	m, tm := tmuxManager(t, "term")
	ctx := context.Background()
	j := startJob(t, m, "echo ready; sleep 60", t.TempDir())
	waitFileHas(t, m.path(j.ID, ".log"), "ready")
	msg, err := m.kill(ctx, j, "TERM", false)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, msg, "now exited 143")
	if _, err := tm("kill-session", "-t", tmuxSession(j.Session)); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, j); st.Exit == nil || *st.Exit != 143 {
		t.Errorf("after its session was killed: %+v, want exited 143", st)
	}
}

// A tmux job that redirects all its input and output away from its terminal
// keeps running: nothing may close the terminal under it, which would hang
// it up.
func TestTmuxJobWithoutTerminal(t *testing.T) {
	m, _ := tmuxManager(t, "noterm")
	ctx := context.Background()
	j := startJob(t, m, "echo ready; exec </dev/null >/dev/null 2>&1; sleep 30", t.TempDir())
	waitFileHas(t, m.path(j.ID, ".log"), "ready")
	time.Sleep(500 * time.Millisecond)
	if st := m.state(ctx, j); !st.Running {
		t.Fatalf("state %+v, want running", st)
	}
}

// Killing a job's tmux session (as a person may) still ends the job: the
// hangup must reach the command, not just the wrapper.
func TestTmuxKillSessionEndsJob(t *testing.T) {
	m, tm := tmuxManager(t, "hangup")
	cwd := t.TempDir()
	j := startJob(t, m, "echo $$ > pid; echo ready; while :; do sleep 0.2; done", cwd)
	waitFileHas(t, m.path(j.ID, ".log"), "ready")
	b, _ := os.ReadFile(filepath.Join(cwd, "pid"))
	shell, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() { // it may have survived
			_ = signalGroup(shell, "KILL")
		}
	})
	if _, err := tm("kill-session", "-t", tmuxSession(j.Session)); err != nil {
		t.Fatal(err)
	}
	// The command's shell, wherever it runs, and every process left in the
	// job's process group.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		pids, err := groupMembers(context.Background(), j.PID)
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) == 0 && !processAlive(shell) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job survived its session: its shell alive %v, its group %v", processAlive(shell), pids)
		}
	}
}

// job_kill HUP passes the wrapper by, so a job whose command left the
// wrapper's process group gets nothing, and the reply must say so.
func TestTmuxJobHupOwnGroup(t *testing.T) {
	if !have("setsid") {
		t.Skip("needs setsid")
	}
	m, _ := tmuxManager(t, "owngroup")
	cwd := t.TempDir()
	// exec: setsid then runs in the shell's process, which does not lead its
	// group, so it moves the command to a session (and group) of its own.
	j := startJob(t, m, "echo $$ > pid; exec setsid sleep 30", cwd)
	pidFile := filepath.Join(cwd, "pid")
	waitFileHas(t, pidFile, "\n")
	b, _ := os.ReadFile(pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = signalGroup(pid, "KILL") })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if pids, _ := groupMembers(context.Background(), j.PID); len(pids) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never left the wrapper's process group")
		}
	}
	msg, err := m.kill(context.Background(), j, "HUP", false)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, msg, "no process besides its wrapper shell", "now running")
	if strings.Contains(msg, "sent SIGHUP") || strings.Contains(msg, "try signal KILL") {
		t.Errorf("job_kill HUP: %q", msg)
	}
}
