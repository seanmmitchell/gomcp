//go:build unix

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

// stdioChild is gomcp serving stdio to a test, over pipes the test can
// close as an SSH server does when its client goes away.
type stdioChild struct {
	cmd     *exec.Cmd
	dir     string
	in      *os.File // the child's stdin
	out     *os.File // its stdout
	errPipe *os.File // its stderr
	lines   chan string
}

// startStdio starts gomcp on stdio, initializes it and has it run a bash
// command that is still running when this returns.
func startStdio(t *testing.T, command string) *stdioChild {
	t.Helper()
	dir := privateDir(t)
	c := &stdioChild{dir: dir, lines: make(chan string, 10)}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c.in, c.out, c.errPipe = inW, outR, errR
	c.cmd = exec.Command(os.Args[0], "serve", "--data-dir", dir, "--job-backend", "pipe",
		"--tmux-socket", fmt.Sprintf("gomcp-test-%d", os.Getpid()), "--shell", "sh -c")
	c.cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1")
	c.cmd.Stdin, c.cmd.Stdout, c.cmd.Stderr = inR, outW, errW
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	inR.Close()
	outW.Close()
	errW.Close()
	t.Cleanup(func() {
		c.in.Close()
		c.out.Close()
		c.errPipe.Close()
		if c.cmd.ProcessState == nil {
			c.cmd.Process.Kill()
			c.cmd.Wait()
		}
		// A gomcp that died early leaves the command running.
		if b, err := os.ReadFile(filepath.Join(dir, "marker")); err == nil && t.Failed() {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
		close(c.lines)
	}()
	go io.Copy(io.Discard, errR) // the log, until the test closes it

	c.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	select {
	case line := <-c.lines:
		if !strings.Contains(line, `"id":1`) {
			t.Fatalf("initialize: %s", line)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no answer to initialize")
	}
	c.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bash","arguments":{"command":"echo $$ > marker; `+command+`","cwd":"`+dir+`"}}}`)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(filepath.Join(dir, "marker")); strings.HasSuffix(string(b), "\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
	}
	return c
}

func (c *stdioChild) send(t *testing.T, msg string) {
	t.Helper()
	if _, err := io.WriteString(c.in, msg+"\n"); err != nil {
		t.Fatal(err)
	}
}

// exit waits for gomcp to end and checks it exited 0, not by a signal,
// with the end of the bash call recorded: failed, with an error that
// contains wantErr. (Its start alone leaves a record that is not ok.)
func (c *stdioChild) exit(t *testing.T, wantErr string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("gomcp did not exit")
	}
	if ws, ok := c.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		t.Fatalf("gomcp was killed by %v", ws.Signal())
	}
	if code := c.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("gomcp exited %d", code)
	}
	st, err := audit.Open(context.Background(), audit.Options{Driver: "sqlite", DSN: filepath.Join(c.dir, "audit.db"), MaxOutput: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recs, err := st.Query(context.Background(), tools.AuditQuery{Tool: "bash"})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].OK || recs[0].State != "" || recs[0].Error == "" || !strings.Contains(recs[0].Error, wantErr) {
		t.Fatalf("audit records = %+v; want one bash call that ended, failed with %q", recs, wantErr)
	}
}

func TestStdioCancelThenDisconnect(t *testing.T) {
	// An explicit cancel still reaches the worker if the client then
	// disconnects immediately and gomcp loses all three standard streams.
	c := startStdio(t, "exec sleep 30")
	c.send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	c.in.Close()
	c.out.Close()
	c.errPipe.Close()
	c.exit(t, "")
}

func TestHangupStopsGracefully(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("started with SIGHUP ignored, which gomcp keeps")
	}
	c := startStdio(t, "while [ ! -f release ]; do sleep 0.1; done; echo completed")
	if err := c.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	st, err := audit.Open(t.Context(), audit.Options{Driver: "sqlite", DSN: filepath.Join(c.dir, "audit.db"), MaxOutput: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	untilRestart(t, func() bool {
		rows, err := st.Query(t.Context(), tools.AuditQuery{Tool: "bash"})
		return err == nil && len(rows) == 1 && rows[0].OK && strings.Contains(rows[0].Output, "completed")
	})
}
