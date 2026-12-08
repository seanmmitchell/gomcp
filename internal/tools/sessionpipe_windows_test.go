package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The launcher owns the sole job-object handle. Killing it without running
// cleanup exercises the kernel's behavior on both sides of the handoff.
func TestSessionPipeLauncherExit(t *testing.T) {
	for _, phase := range []string{"pending", "released"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionPipeLauncherHelper$")
			cmd.Env = append(os.Environ(), "GOMCP_TEST_HANDOFF="+phase, "GOMCP_TEST_HANDOFF_DIR="+t.TempDir())
			cmd.Stderr = os.Stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			var pid uint32
			if _, err := fmt.Fscan(stdout, &pid); err != nil {
				t.Fatalf("launcher did not publish its child: %v", err)
			}
			child, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(child)
			defer func() {
				_ = windows.TerminateProcess(child, 1)
				_, _ = windows.WaitForSingleObject(child, 5000)
			}()
			if state, err := windows.WaitForSingleObject(child, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
				t.Fatalf("child exited before launcher: state=%d, err=%v", state, err)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || cmd.ProcessState == nil {
				t.Fatalf("expected launcher termination: %v", err)
			}
			var wait uint32 = 5000
			want := uint32(windows.WAIT_OBJECT_0)
			if phase == "released" {
				wait, want = 300, uint32(windows.WAIT_TIMEOUT)
			}
			if state, err := windows.WaitForSingleObject(child, wait); err != nil || state != want {
				t.Fatalf("child after launcher exit: state=%d, want %d, err=%v", state, want, err)
			}
		})
	}
}

func TestSessionPipeLauncherHelper(t *testing.T) {
	phase := os.Getenv("GOMCP_TEST_HANDOFF")
	if phase == "" {
		t.Skip("subprocess for TestSessionPipeLauncherExit")
	}
	dir := os.Getenv("GOMCP_TEST_HANDOFF_DIR")
	t.Setenv("GOMCP_TEST_SLEEP", "1")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSleep$")
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: windows.ComposeCommandLine(cmd.Args)}
	log, err := os.Create(filepath.Join(dir, "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	child, err := startSessionPipe(cmd, log)
	if err != nil {
		t.Fatal(err)
	}
	if phase == "released" {
		ready := filepath.Join(dir, "ready")
		if err := os.WriteFile(ready, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := child.finishStartup(ready); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println(child.pid)
	// The parent keeps this pipe open until it kills the launcher.
	var buf [1]byte
	_, _ = os.Stdin.Read(buf[:])
}
