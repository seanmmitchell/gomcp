//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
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

// Run real stdio servers and an independently owned worker. Interrupt startup
// on either side of publication, then follow a live task across two restarts.
func TestDurableJobSurvivesRestart(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("needs tmux")
	}
	// Unix sockets have a short pathname limit, especially on macOS.
	root, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "gomcp-durable-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	task := filepath.Join(dir, "report")
	script := `#!/bin/sh
echo run >> "$0.runs"
echo "$SSH_AUTH_SOCK" > "$0.worker-env"
echo initial-output
while [ ! -f "$0.release" ]; do sleep 0.05; done
echo final-output
exit 23
`
	if err := os.WriteFile(task, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	// Stop only the submitting MCP process at a specific tmux call. The
	// worker and the observing server use the real tmux throughout.
	shimDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(shimDir, 0700); err != nil {
		t.Fatal(err)
	}
	shim := `#!/bin/sh
for arg do
    case "$GOMCP_STAGE:$arg" in
        shutdown:new-session)
            : > "$GOMCP_PAUSED"
            exec sleep 60 ;;
        reserve:new-session) ;;
        prepare:pipe-pane|abort:pipe-pane) "$GOMCP_TMUX" "$@" || exit $? ;;
        commit:'#{session_name} #{pane_dead} #{pane_pid} g#{pane_dead_signal}') ;;
        *) continue ;;
    esac
    kill -STOP "$PPID" || exit 1
    : > "$GOMCP_PAUSED"
    exit 0
done
exec "$GOMCP_TMUX" "$@"
`
	if err := os.WriteFile(filepath.Join(shimDir, "tmux"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	dataDir := dir
	connect := func(t *testing.T, stage string) (*mcp.ClientSession, *exec.Cmd) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "serve", "--data-dir", dataDir, "--durable-jobs-dir", dir, "--audit-db", "off", "--job-backend", "pipe")
		cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1", "SSH_AUTH_SOCK=/submitter-agent")
		if stage != "" {
			cmd.Env = append(cmd.Env, "PATH="+shimDir+":"+os.Getenv("PATH"), "GOMCP_TMUX="+realTmux,
				"GOMCP_STAGE="+stage, "GOMCP_PAUSED="+filepath.Join(dir, "paused-"+stage))
		}
		cmd.Stderr = os.Stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "restart-test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session, cmd
	}
	call := func(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, wantError bool) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) == 0 {
			t.Fatalf("%s returned no content", tool)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError != wantError {
			t.Fatalf("%s: %s (isError %t)", tool, text, res.IsError)
		}
		return text
	}
	cs, server := connect(t, "")
	launch := map[string]any{"command": "report", "durable": true}
	if out := call(t, cs, "bash", launch, true); !strings.Contains(out, "independent tmux worker") {
		t.Fatal(out)
	}
	socket := filepath.Join(dir, "durable.sock")
	worker := exec.Command("tmux", "-D", "-f", os.DevNull, "-S", socket)
	worker.Env = append(os.Environ(), "SSH_AUTH_SOCK=/worker-agent")
	worker.Stderr = os.Stderr
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Process.Signal(syscall.SIGTERM); _ = worker.Wait() }()
	waitFor := func(t *testing.T, path string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", path)
	}
	waitFor(t, socket)
	// The lost reply leaves the client without an ID. Discover the job
	// through another server, just as a reconnecting client would.
	for _, stage := range []string{"reserve", "prepare", "abort", "shutdown", "commit"} {
		t.Run(stage, func(t *testing.T) {
			submit, launcher := connect(t, stage)
			defer func() { _ = launcher.Process.Kill(); _ = submit.Close() }()
			type reply struct {
				res *mcp.CallToolResult
				err error
			}
			result := make(chan reply, 1)
			go func() {
				res, err := submit.CallTool(ctx, &mcp.CallToolParams{Name: "bash", Arguments: launch})
				result <- reply{res, err}
			}()
			waitFor(t, filepath.Join(dir, "paused-"+stage))
			listed := call(t, cs, "job_list", nil, false)
			var id int
			_, row, ok := strings.Cut(listed, "\n")
			if !ok {
				t.Fatalf("job missing while launcher is paused: %s", listed)
			}
			if _, err := fmt.Sscan(row, &id); err != nil || id < 1 {
				t.Fatalf("job ID missing: %s", listed)
			}
			args := map[string]any{"id": id}
			if stage != "commit" {
				if !strings.Contains(listed, "starting (") {
					t.Fatal(listed)
				}
				call(t, cs, "job_kill", map[string]any{"id": id, "remove": true}, true)
			}
			if stage == "abort" {
				metaPath := filepath.Join(dir, "jobs", strconv.Itoa(id)+".json")
				b, err := os.ReadFile(metaPath)
				if err != nil {
					t.Fatal(err)
				}
				var intent struct {
					Job struct{ Started time.Time } `json:"durable_job"`
				}
				if err := json.Unmarshal(b, &intent); err != nil {
					t.Fatal(err)
				}
				decision := filepath.Join(dir, "jobs", fmt.Sprintf("%d.%d.launch", id, intent.Job.Started.UnixNano()))
				if err := os.Link(metaPath, decision); err != nil {
					t.Fatal(err)
				}
				if out := call(t, cs, "job_list", nil, false); !strings.Contains(out, "interrupted during startup") {
					t.Fatal(out)
				}
				if out := call(t, cs, "wait_for", map[string]any{"job": id, "timeout": 1}, false); !strings.Contains(out, "interrupted during startup") {
					t.Fatal(out)
				}
				call(t, cs, "job_kill", map[string]any{"id": id, "remove": true}, false)
				call(t, cs, "job_output", args, true)
				if files, err := os.ReadDir(filepath.Join(dir, "jobs")); err != nil || len(files) != 1 || files[0].Name() != "next" {
					t.Fatalf("files left with publisher paused: %v, %v", files, err)
				}
				if err := launcher.Process.Signal(syscall.SIGCONT); err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-result:
					if got.err != nil || !got.res.IsError {
						t.Fatalf("late publisher reported success: %+v", got)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if _, err := os.Stat(task + ".runs"); !os.IsNotExist(err) {
					t.Fatalf("aborted task ran: %v", err)
				}
				if _, err := os.Stat(decision); !os.IsNotExist(err) {
					t.Fatalf("aborted decision left after publisher returned: %v", err)
				}
				return
			}
			sig := os.Kill
			if stage == "shutdown" {
				sig = syscall.SIGTERM
			}
			if err := launcher.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if stage != "shutdown" {
				_ = submit.Close()
			}
			select {
			case got := <-result:
				if got.err == nil && (stage != "shutdown" || !got.res.IsError) {
					t.Fatalf("unexpected submission reply: %+v", got)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			_ = submit.Close()
			observer, _ := connect(t, "")
			defer observer.Close()
			if stage == "commit" {
				out := call(t, observer, "job_output", map[string]any{"id": id, "wait_for": "initial-output", "wait": 5}, false)
				if !strings.HasSuffix(out, "initial-output") {
					t.Fatal(out)
				}
				if err := os.WriteFile(task+".release", nil, 0600); err != nil {
					t.Fatal(err)
				}
				if out := call(t, observer, "wait_for", map[string]any{"job": id, "timeout": 5}, false); !strings.Contains(out, "exited 23") {
					t.Fatal(out)
				}
				if runs, err := os.ReadFile(task + ".runs"); err != nil || string(runs) != "run\n" {
					t.Fatalf("executions: %q, %v", runs, err)
				}
				if env, err := os.ReadFile(task + ".worker-env"); err != nil || string(env) != "/worker-agent\n" {
					t.Fatalf("task SSH_AUTH_SOCK = %q, %v", env, err)
				}
				for _, suffix := range []string{".release", ".runs", ".worker-env"} {
					if err := os.Remove(task + suffix); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if out := call(t, observer, "wait_for", map[string]any{"job": id, "timeout": 5}, false); !strings.Contains(out, "interrupted during startup") {
					t.Fatal(out)
				}
				if _, err := os.Stat(task + ".runs"); !os.IsNotExist(err) {
					t.Fatalf("uncommitted task ran: %v", err)
				}
			}
			call(t, observer, "job_kill", map[string]any{"id": id, "remove": true}, false)
			call(t, observer, "job_output", args, true)
			if files, err := os.ReadDir(filepath.Join(dir, "jobs")); err != nil || len(files) != 1 || files[0].Name() != "next" {
				t.Fatalf("files after removing job %d: %v, %v", id, files, err)
			}
		})
	}
	started := call(t, cs, "bash", launch, false)
	var id int
	if _, err := fmt.Sscanf(started, "started durable job %d", &id); err != nil {
		t.Fatal(started)
	}
	args := map[string]any{"id": id}
	out := call(t, cs, "job_output", map[string]any{"id": id, "wait_for": "initial-output", "wait": 5}, false)
	if !strings.HasSuffix(out, "initial-output") {
		t.Fatal(out)
	}
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cs.Close()

	cs, _ = connect(t, "")
	if out := call(t, cs, "job_list", nil, false); !strings.Contains(out, "running (durable)") {
		t.Fatal(out)
	}
	if out := call(t, cs, "job_input", map[string]any{"id": id, "input": "hello"}, true); !strings.Contains(out, "do not accept input") {
		t.Fatal(out)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(task+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(dir, "jobs", strconv.Itoa(id)+".exit"))

	// The final component stays a real directory. Reopen it through a
	// parent symlink so the path spelling changes on the replacement MCP.
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(filepath.Dir(dir), alias); err != nil {
		t.Fatal(err)
	}
	dataDir = filepath.Join(alias, filepath.Base(dir))
	cs, _ = connect(t, "")
	if out := call(t, cs, "wait_for", map[string]any{"job": id, "timeout": 5}, false); !strings.Contains(out, "exited 23") {
		t.Fatal(out)
	}
	if out := call(t, cs, "job_output", args, false); !strings.Contains(out, "final-output") || strings.Contains(out, "initial-output") {
		t.Fatal(out)
	}
	if runs, err := os.ReadFile(task + ".runs"); err != nil || string(runs) != "run\n" {
		t.Fatalf("executions: %q, %v", runs, err)
	}
	call(t, cs, "job_kill", map[string]any{"id": id, "remove": true}, false)
	call(t, cs, "job_output", args, true)
	// The independent worker remains up after the records are removed.
	// Its retained panes must be gone as well.
	sessions, err := exec.CommandContext(ctx, realTmux, "-N", "-S", socket, "list-sessions", "-F", "#{session_name}").CombinedOutput()
	if err != nil || strings.TrimSpace(string(sessions)) != "" {
		t.Fatalf("sessions remaining on the worker: %q, %v", sessions, err)
	}
}
