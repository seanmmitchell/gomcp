package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// statefulConfig is a stateful server's config with its own data and
// workspace directories.
func statefulConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{Mode: ModeStateful, DataDir: filepath.Join(dir, "data"), WorkspaceDir: filepath.Join(dir, "ws")}
}

var sessionIDRe = regexp.MustCompile(`session (s[0-9a-f]{12}) started`)

// startSession opens a session and returns its id.
func startSession(t *testing.T, cs *mcp.ClientSession, topic string) string {
	t.Helper()
	out := ok(t, cs, "session_start", map[string]any{"topic": topic})
	m := sessionIDRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("session_start: no id in %q", out)
	}
	return m[1]
}

// needShell skips a test that needs the session shell to keep state.
func needShell(t *testing.T) {
	t.Helper()
	if !posixShell(defaultShell()) {
		t.Skip("no POSIX shell: sessions keep no shell state here")
	}
}

// sessionBash returns a function that runs a command in session id and
// returns its output; extra are more arguments, as name, value pairs.
func sessionBash(t *testing.T, cs *mcp.ClientSession, id string) func(cmd string, extra ...any) string {
	return func(cmd string, extra ...any) string {
		t.Helper()
		args := map[string]any{"session": id, "command": cmd}
		for i := 0; i+1 < len(extra); i += 2 {
			args[extra[i].(string)] = extra[i+1]
		}
		out, _ := call(t, cs, "bash", args)
		return out
	}
}

func TestSessionToolsPerMode(t *testing.T) {
	stateless := connect(t, Config{})
	res, err := stateless.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if strings.HasPrefix(tool.Name, "session_") {
			t.Errorf("stateless mode serves %s", tool.Name)
		}
		if strings.Contains(string(mustJSON(t, tool.InputSchema)), `"session"`) {
			t.Errorf("stateless %s takes a session", tool.Name)
		}
	}
	// A session argument is refused in stateless mode, as any unknown one.
	if _, isErr := call(t, stateless, "list_directory", map[string]any{"session": "s0a1b2c3d4e5f"}); !isErr {
		t.Error("stateless list_directory took a session argument")
	}

	cs := connect(t, statefulConfig(t))
	res, err = cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		schema := string(mustJSON(t, tool.InputSchema))
		needs := !slices.Contains(sessionFree, tool.Name)
		if got := strings.Contains(schema, `"required":["session"`); got != needs {
			t.Errorf("%s requires a session: %v, want %v (%s)", tool.Name, got, needs, schema)
		}
		if !strings.Contains(schema, `"session"`) {
			t.Errorf("%s takes no session argument", tool.Name)
		}
		if strings.Contains(schema, "the home directory") {
			t.Errorf("%s: a path is described as relative to the home directory: %s", tool.Name, schema)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == slices.Contains(Mutating, tool.Name) {
			t.Errorf("%s: wrong readOnlyHint", tool.Name)
		}
	}
	if len(names) != len(Names)-1 { // all but audit_log, without an audit store
		t.Errorf("stateful mode serves %v, want all of %v but audit_log", names, Names)
	}

	// Read-only: no session_close (sessions end by idle expiry).
	ro := statefulConfig(t)
	ro.ReadOnly = true
	res, err = connect(t, ro).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names = nil
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "session_start") || !slices.Contains(names, "session_list") || slices.Contains(names, "session_close") {
		t.Errorf("read-only stateful tools: %v", names)
	}

	if _, err := Register(mcp.NewServer(&mcp.Implementation{Name: "t"}, nil), Config{Mode: ModeStateful, DataDir: t.TempDir(), Disabled: []string{"session_start"}}); err == nil {
		t.Error("session_start was turned off in stateful mode")
	}
	if _, err := Register(nil, Config{Mode: "sticky"}); err == nil {
		t.Error("an unknown mode was accepted")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSessionRequired(t *testing.T) {
	cfg := statefulConfig(t)
	cs := connect(t, cfg)
	// Without a session the call is refused, by the schema.
	if _, isErr := call(t, cs, "list_directory", nil); !isErr {
		t.Error("a call without a session ran")
	}
	fails(t, cs, "list_directory", map[string]any{"session": "s0a1b2c3d4e5f"}, "no session s0a1b2c3d4e5f")
	fails(t, cs, "list_directory", map[string]any{"session": "../x"}, `"../x" is not a session id`)
	fails(t, cs, "list_directory", map[string]any{"session": "main"}, `"main" is not a session id`)
	fails(t, cs, "list_directory", map[string]any{"session": ""}, "Call session_start")
	fails(t, cs, "session_start", map[string]any{"topic": " "}, "topic is required")
	if _, isErr := call(t, cs, "session_start", nil); !isErr {
		t.Error("session_start ran without a topic")
	}
	if entries, _ := os.ReadDir(filepath.Join(cfg.DataDir, "sessions")); len(entries) != 0 {
		t.Errorf("a refused session_start left %d entries", len(entries))
	}

	id := startSession(t, cs, "test\nwith a newline")
	ws := filepath.Join(cfg.WorkspaceDir, id)
	if !isDir(ws) {
		t.Fatalf("no workspace %s", ws)
	}
	// Relative paths, and the default directory, are the session's.
	if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	contains(t, ok(t, cs, "read_file", map[string]any{"session": id, "path": "notes.txt"}), "hello")
	contains(t, ok(t, cs, "list_directory", map[string]any{"session": id}), "notes.txt")
	contains(t, ok(t, cs, "find_files", map[string]any{"session": id, "name": "notes*"}), "notes.txt")
	ok(t, cs, "write_file", map[string]any{"session": id, "path": "sub/new.txt", "content": "x"})
	if _, err := os.Stat(filepath.Join(ws, "sub", "new.txt")); err != nil {
		t.Errorf("write_file with a relative path: %v", err)
	}

	// The free tools take a session too, so passing it everywhere works.
	ok(t, cs, "session_start", map[string]any{"session": id, "topic": "another"})
	contains(t, ok(t, cs, "session_list", nil), id, "open", "test with a newline")
	contains(t, ok(t, cs, "session_list", map[string]any{"id": id}), "workspace:", ws)
	fails(t, cs, "session_list", map[string]any{"id": "../x"}, "not a session id")
	// session is ignored there, as on session_start: it lists every session.
	contains(t, ok(t, cs, "session_list", map[string]any{"session": id}), "ID", id)

	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "closed", "is kept")
	fails(t, cs, "list_directory", map[string]any{"session": id}, "was closed")
	fails(t, cs, "session_close", map[string]any{"session": id}, "was closed")
	if out := ok(t, cs, "session_list", nil); strings.Contains(out, id) {
		t.Errorf("a closed session is listed as open: %s", out)
	}
	contains(t, ok(t, cs, "session_list", map[string]any{"all": true}), id, "closed")
	if !isDir(ws) {
		t.Error("closing removed a workspace with files")
	}

	// An empty workspace goes with its session.
	id2 := startSession(t, cs, "empty")
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id2}), "was empty and is removed")
	if isDir(filepath.Join(cfg.WorkspaceDir, id2)) {
		t.Error("an empty workspace was kept")
	}
}

// TestSessionWithoutBash: a server without bash keeps no workspaces, and
// may not close a session that a server with bash started.
func TestSessionWithoutBash(t *testing.T) {
	cfg := statefulConfig(t)
	full := connect(t, cfg)
	id := startSession(t, full, "full")
	ok(t, full, "write_file", map[string]any{"session": id, "path": "f.txt", "content": "x"})

	nobash := cfg
	nobash.Disabled = []string{"bash"}
	cs := connect(t, nobash)
	id2 := startSession(t, cs, "no shell")
	if isDir(filepath.Join(cfg.WorkspaceDir, id2)) {
		t.Error("a server without bash made a workspace")
	}
	fails(t, cs, "session_close", map[string]any{"session": id}, "cannot close")
	out := ok(t, cs, "session_list", nil)
	contains(t, out, id, id2, "full")
	if strings.Contains(out, "CWD") || strings.Contains(out, cfg.WorkspaceDir) {
		t.Errorf("session_list shows directories on a server without bash:\n%s", out)
	}
	contains(t, ok(t, cs, "session_list", map[string]any{"id": id}), withheld)
	// Its relative paths do not follow the other server's session either.
	if out := ok(t, cs, "list_directory", map[string]any{"session": id}); strings.Contains(out, id) {
		t.Errorf("a server without bash resolved a path in the session's directory:\n%s", out)
	}
	ok(t, cs, "session_close", map[string]any{"session": id2})
	ok(t, full, "session_close", map[string]any{"session": id})
	out, failed := call(t, cs, "list_directory", map[string]any{"session": id})
	if !failed || !strings.Contains(out, "was closed") || strings.Contains(out, cfg.WorkspaceDir) {
		t.Fatalf("restricted closed-session error: %q", out)
	}
}

func TestSessionShellState(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cs := connect(t, cfg)
	id := startSession(t, cs, "shell")
	bash := sessionBash(t, cs, id)
	ws := filepath.Join(cfg.WorkspaceDir, id)

	// The first call starts in the workspace, with the session's id.
	contains(t, bash(`echo "id=$GOMCP_SESSION ws=$GOMCP_WORKSPACE"`), "id="+id)
	if out := bash("pwd"); !sameDirOutput(firstLine(out), ws) {
		t.Errorf("first call ran in %q, want %s", out, ws)
	}

	// cd and export carry over; so do unset and a value with quotes and
	// newlines. The result says where the session is now.
	out := bash("mkdir -p sub/deeper && cd sub && export GREETING='it'\"'\"'s\nfine' COUNT=1")
	contains(t, out, "[session cwd: ", "sub]")
	if out := bash("pwd"); !sameDirOutput(firstLine(out), filepath.Join(ws, "sub")) {
		t.Errorf("cd was lost: %q", out)
	} else if strings.Contains(out, "session cwd") {
		t.Errorf("a call that did not move the session says it did: %q", out)
	}
	contains(t, bash(`printf '[%s]' "$GREETING"`), "[it's\nfine]")
	bash("export COUNT=$((COUNT+1))")
	contains(t, bash(`echo "count=$COUNT"`), "count=2")
	bash("unset COUNT")
	contains(t, bash(`echo "count=${COUNT-unset}"`), "count=unset")

	// Unexported variables last one call.
	bash("LOCAL=1")
	contains(t, bash(`echo "local=${LOCAL-unset}"`), "local=unset")

	// exit and a failing command still save; cd - works across calls.
	contains(t, bash("cd deeper && export AFTER=1 && exit 3"), "[exit code 3]")
	contains(t, bash(`basename "$PWD"; echo "after=$AFTER"`), "deeper", "after=1")
	contains(t, bash(`cd - >/dev/null && basename "$PWD"`), "sub")

	// cwd runs one call elsewhere: the session stays where it was.
	other := t.TempDir()
	out = bash("pwd && export FROM_CWD=1 && cd ..", "cwd", other)
	if !sameDirOutput(firstLine(out), other) {
		t.Errorf("cwd: %q", out)
	}
	contains(t, out, "cwd was given")
	contains(t, bash(`basename "$PWD"; echo "from=$FROM_CWD"`), "sub", "from=1")

	// The session's state is in its own files, values out of session.json.
	b, err := os.ReadFile(filepath.Join(cfg.DataDir, "sessions", id, "session.json"))
	if err != nil || strings.Contains(string(b), "fine") {
		t.Errorf("session.json: %s (%v)", b, err)
	}
	contains(t, ok(t, cs, "session_list", map[string]any{"id": id}), "GREETING")

	// Another session starts fresh.
	contains(t, sessionBash(t, cs, startSession(t, cs, "other"))(`echo "g=${GREETING-unset}"`), "g=unset")

	// A removed directory sends the next call to the workspace.
	bash("mkdir -p doomed && cd doomed")
	if err := os.RemoveAll(filepath.Join(ws, "sub", "doomed")); err != nil {
		t.Fatal(err)
	}
	contains(t, bash("pwd"), "is gone")
	// That call moved the session to where it ended.
	if out := bash("pwd"); strings.Contains(out, "is gone") || !sameDirOutput(firstLine(out), ws) {
		t.Errorf("the call after the fallback: %q", out)
	}

	// Closed during a call (from another server): nothing is saved, the
	// variables stay deleted.
	calls := filepath.Join(cfg.DataDir, "sessions", id, "calls")
	result := make(chan string, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "bash",
			Arguments: map[string]any{"session": id, "command": "sleep 3; export LATE=secret"}})
		if err != nil {
			result <- err.Error()
			return
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		result <- b.String()
	}()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if e, _ := os.ReadDir(calls); len(e) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call did not start")
		}
	}
	ok(t, connect(t, cfg), "session_close", map[string]any{"session": id})
	contains(t, <-result, "closed during this call")
	for _, f := range []string{"env", "env.sh"} {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "sessions", id, f)); err == nil {
			t.Errorf("%s kept after a close during a call", f)
		}
	}
}

// TestSessionShellGuards runs the commands that could trip the session
// shell's save, in every POSIX shell here.
func TestSessionShellGuards(t *testing.T) {
	needShell(t)
	shells := [][]string{defaultShell()}
	for _, sh := range []string{"sh", "dash"} {
		if have(sh) {
			shells = append(shells, []string{sh, "-c"})
		}
	}
	for _, shell := range shells {
		t.Run(shell[0], func(t *testing.T) {
			cfg := statefulConfig(t)
			cfg.Shell = shell
			cs := connect(t, cfg)
			// fresh runs cmd in a new session and returns the session's
			// variables (names) and directory afterwards, with the output.
			fresh := func(cmd string) (out, exports, after string) {
				t.Helper()
				id := startSession(t, cs, "guard")
				bash := sessionBash(t, cs, id)
				out = bash(cmd)
				exports = ok(t, cs, "session_list", map[string]any{"id": id})
				after = bash(`echo "dir=$(basename "$PWD")"`)
				return out, exports, after
			}
			exportsOnly := func(detail string, want ...string) {
				t.Helper()
				var line string
				for _, l := range strings.Split(detail, "\n") {
					if strings.HasPrefix(l, "exports:") {
						line = strings.TrimSpace(strings.TrimPrefix(l, "exports:"))
					}
				}
				if got := strings.Fields(line); !slices.Equal(got, want) {
					t.Errorf("session keeps %v, want %v\n%s", got, want, detail)
				}
			}
			for _, c := range []struct{ name, cmd string }{
				{"IFS", "IFS=:; export C=1"},
				{"empty IFS", "IFS=; export C=1"},
				{"set -a", "set -a; C=1"},
				{"set -C", "set -C; export C=1"},
				{"set -eu", "set -eu; export C=1; false"},
				{"umask", "umask 777; export C=1"},
				{"user functions", "dump() { echo DUMP; }; save() { echo SAVE; }; export C=1"},
				{"broken PATH", "export C=1; PATH=/nonexistent"},
				{"user EXIT trap", "trap 'echo cleanup' EXIT; export C=1"},
			} {
				out, exports, _ := fresh(c.cmd)
				want := []string{"C"}
				if c.name == "broken PATH" {
					want = []string{"C", "PATH"}
				}
				if strings.Contains(out, "DUMP") || strings.Contains(out, "SAVE") || strings.Contains(out, "not saved") {
					t.Errorf("%s: %s", c.name, out)
				}
				exportsOnly(exports, want...)
			}

			// set -x traces the command, not the save (which would print
			// every variable's value).
			out, _, _ := fresh("export SECRETISH=1; set -x; true")
			if strings.Contains(out, "printf") || strings.Contains(out, "PATH=") || strings.Contains(out, "__gomcp") {
				t.Errorf("set -x traced the save:\n%s", out)
			}

			// Names the wrapper uses are the command's own.
			_, exports, _ := fresh("export n=5 v=7 rc=1")
			exportsOnly(exports, "n", "rc", "v")

			// The command's traps and settings stay its own: its EXIT trap
			// runs with its umask, and its ERR trap (bash) fires once.
			out, _, _ = fresh(`umask 022; trap 'echo "exit umask=$(umask)"' EXIT; true`)
			contains(t, out, "exit umask=0022")
			if strings.HasPrefix(filepath.Base(shell[0]), "bash") {
				out, _, _ = fresh(`trap 'echo "err: $BASH_COMMAND"' ERR; false`)
				if n := strings.Count(out, "err:"); n != 1 || strings.Contains(out, "gomcp") {
					t.Errorf("the ERR trap fired %d times:\n%s", n, out)
				}
				// An exported array reaches no program: it is not kept.
				_, exports, _ = fresh("declare -ax ARR=(one two); export C=1")
				exportsOnly(exports, "C")
			}

			// Globbing works, the positional parameters are empty, and line
			// numbers are the command's own (bash 4 and later: bash 3.2,
			// macOS's bash and sh, numbers the lines of an eval from 1).
			out, _, _ = fresh("touch a.txt b.txt; echo *.txt; echo \"args=$# bash=${BASH_VERSINFO-0}\"\nnosuchcommand_x")
			contains(t, out, "a.txt b.txt", "args=0")
			old := regexp.MustCompile(`bash=[1-3]\b`).MatchString(out)
			if !old && !strings.Contains(out, "line 2") && !strings.Contains(out, ": 2:") { // bash, dash
				t.Errorf("the error is not on line 2:\n%s", out)
			}

			// exit saves, with its status; a cd is kept.
			out, exports, after := fresh("mkdir d && cd d && export C=1 && exit 3")
			contains(t, out, "[exit code 3]")
			contains(t, exports, " C")
			contains(t, after, "dir=d")
		})
	}
}

// TestSessionLogin: a login profile that changes directory does not move
// the session, and ~/.bash_logout runs only when the command exits.
func TestSessionLogin(t *testing.T) {
	needShell(t)
	if filepath.Base(defaultShell()[0]) != "bash" && filepath.Base(defaultShell()[0]) != "bash.exe" {
		t.Skip("not bash -l")
	}
	home := t.TempDir()
	marker := filepath.Join(home, "logout-ran")
	profile := "cd /\n"
	logout := "echo x >> '" + filepath.ToSlash(marker) + "'\n"
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".bash_logout"), []byte(logout), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	cfg := statefulConfig(t)
	cs := connect(t, cfg)
	id := startSession(t, cs, "login")
	bash := sessionBash(t, cs, id)
	if out := bash("pwd"); !sameDirOutput(firstLine(out), filepath.Join(cfg.WorkspaceDir, id)) || strings.Contains(out, "session cwd") {
		t.Errorf("the profile's cd moved the call: %q", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error(".bash_logout ran for a command that did not exit")
	}
	bash("exit 0")
	if _, err := os.Stat(marker); err != nil {
		t.Error(".bash_logout did not run for exit")
	}
}

func TestSessionTimeoutSaves(t *testing.T) {
	needShell(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM: a timed-out call is killed at once")
	}
	cs := connect(t, statefulConfig(t))
	id := startSession(t, cs, "timeout")
	out := ok(t, cs, "bash", map[string]any{"session": id, "command": "cd / && export SLOW=1 && sleep 30", "timeout": 1})
	contains(t, out, "stopped after 1s timeout")
	contains(t, ok(t, cs, "bash", map[string]any{"session": id, "command": `echo "$PWD slow=$SLOW"`}), "/ slow=1")
}

func TestSessionNotSaved(t *testing.T) {
	needShell(t)
	cs := connect(t, statefulConfig(t))
	id := startSession(t, cs, "exec")
	bash := sessionBash(t, cs, id)
	contains(t, bash("export LOST=1; exec true"), "not saved")
	contains(t, bash(`echo "lost=${LOST-unset}"`), "lost=unset")
}

func TestSharedHostSessionShowsUnassignedJobs(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	started := ok(t, cs, "session_start", map[string]any{"topic": "shared host"})
	contains(t, started, "Jobs and host services are shared across sessions")
	match := sessionIDRe.FindStringSubmatch(started)
	if match == nil {
		t.Fatal(started)
	}
	r := newRegistry(nil, cfg)
	job, err := r.jobs.allocate("")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.jobs.save(jobMeta{ID: job, Backend: "pipe", Started: time.Now(), Command: "legacy-job"}); err != nil {
		t.Fatal(err)
	}
	listed := ok(t, cs, "job_list", map[string]any{"session": match[1]})
	contains(t, listed, "SESSION", "legacy-job")
}

func TestSessionJob(t *testing.T) {
	needShell(t)
	backends := []string{"pipe"}
	if runtime.GOOS != "windows" && have("tmux") {
		backends = append(backends, "tmux")
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) {
			cfg := statefulConfig(t)
			cfg.JobBackend = backend
			cfg.TmuxSocket = fmt.Sprintf("gomcp-test-%d", time.Now().UnixNano())
			if backend == "tmux" {
				t.Cleanup(func() { _ = exec.Command("tmux", "-L", cfg.TmuxSocket, "kill-server").Run() })
			}
			cs := connect(t, cfg)
			id := startSession(t, cs, "jobs")
			job := func(command string) int {
				out := ok(t, cs, "bash", map[string]any{"session": id, "command": command, "background": true})
				m := regexp.MustCompile(`background job (\d+)`).FindStringSubmatch(out)
				if m == nil {
					t.Fatalf("no job id: %s", out)
				}
				return atoi(t, m[1])
			}
			ok(t, cs, "bash", map[string]any{"session": id, "command": "mkdir -p jobdir && cd jobdir && export JOBVAR=seen"})
			j := job(`echo "var=$JOBVAR id=$GOMCP_SESSION"; basename "$PWD"`)
			out := ok(t, cs, "job_output", map[string]any{"session": id, "id": j, "offset": 0, "wait": 10, "wait_for": "jobdir"})
			contains(t, out, "var=seen", "id="+id, "jobdir")
			// Every session sees every job.
			id2 := startSession(t, cs, "other")
			contains(t, ok(t, cs, "job_list", map[string]any{"session": id2}), "SESSION", id)
			if backend == "pipe" {
				reader := job(`IFS= read -r line && printf 'received=%s\n' "$line"`)
				reply := ok(t, cs, "job_input", map[string]any{"session": id, "id": reader, "input": "hello", "wait_for": "received=hello", "wait": 10})
				contains(t, reply, "received=hello")
			}
			if runtime.GOOS == "windows" {
				return // no signals there
			}
			// The command is the job's process, as without sessions: a
			// signal it handles does not end the job.
			j = job(`trap 'echo got-usr1' USR1; echo ready; while :; do sleep 0.1; done`)
			ok(t, cs, "job_output", map[string]any{"session": id, "id": j, "offset": 0, "wait": 10, "wait_for": "ready"})
			if backend == "tmux" {
				observerCfg := cfg
				observerCfg.TmuxSocket += "-other"
				observer := newRegistry(nil, observerCfg)
				meta, err := observer.sessions.load(id)
				if err != nil {
					t.Fatal(err)
				}
				jobs, err := observer.jobs.sessionJobsInUse(t.Context(), meta)
				if err != nil || !slices.Contains(jobs, strconv.Itoa(j)) {
					t.Fatalf("job on its owner's socket missing: %v, %v", jobs, err)
				}
				detail, err := observer.sessionDetail(t.Context(), id)
				if err != nil || !strings.Contains(detail, fmt.Sprintf("%d (running)", j)) {
					t.Fatalf("session detail from another socket: %s (%v)", detail, err)
				}
			}
			contains(t, ok(t, cs, "job_kill", map[string]any{"session": id, "id": j, "signal": "USR1"}), "now running")
			ok(t, cs, "job_output", map[string]any{"session": id, "id": j, "wait": 10, "wait_for": "got-usr1"})
			ok(t, cs, "job_kill", map[string]any{"session": id, "id": j, "signal": "KILL"})
		})
	}
}

func TestSessionAudit(t *testing.T) {
	a := &memAudit{}
	cfg := statefulConfig(t)
	cfg.Audit = a
	cs := connect(t, cfg)
	id := startSession(t, cs, "audit")
	ok(t, cs, "list_directory", map[string]any{"session": id})
	fails(t, cs, "list_directory", map[string]any{"session": "s0a1b2c3d4e5f"}, "no session")
	recs, _ := a.Query(context.Background(), AuditQuery{})
	seen := map[string]bool{}
	for _, r := range recs {
		switch {
		case r.Tool == "session_start" && r.AgentSession == id:
			seen["start"] = true
		case r.Tool == "list_directory" && r.AgentSession == id && r.OK:
			seen["call"] = true
			if strings.Contains(r.Args, "session") {
				t.Errorf("record args hold the session: %+v", r)
			}
		case r.Tool == "list_directory" && r.AgentSession == "s0a1b2c3d4e5f" && !r.OK:
			seen["refused"] = true
		}
	}
	if len(seen) != 3 {
		t.Fatalf("records %v of %+v", seen, recs)
	}
	contains(t, ok(t, cs, "audit_log", map[string]any{"session": id, "in_session": id}), "SESSION", id, "list_directory", "session_start")
}

func sameDirOutput(out, dir string) bool {
	got := strings.TrimSpace(out)
	if runtime.GOOS == "windows" {
		// MSYS prints /c/...: compare the last element.
		return strings.EqualFold(filepath.Base(filepath.FromSlash(got)), filepath.Base(dir))
	}
	a, _ := filepath.EvalSymlinks(got)
	b, _ := filepath.EvalSymlinks(dir)
	return a == b
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestActiveSessionProtectsWait(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.SessionIdle = time.Minute
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	id := startSession(t, cs, "waiting")
	store := newRegistry(nil, cfg).sessions
	file := filepath.Join(t.TempDir(), "ready")
	result := make(chan error, 1)
	go func() {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"session": id, "file": file, "timeout": 15}})
		if err == nil && res.IsError {
			err = fmt.Errorf("wait failed: %v", res.Content)
		}
		result <- err
	}()
	// Wait for the call to hold the shared lock, then run another
	// registry's sweep with a clock beyond the idle deadline.
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		lock := store.activity(id)
		locked, err := lock.TryLock()
		if err != nil {
			t.Fatal(err)
		}
		if !locked {
			break
		}
		_ = lock.Unlock()
		if time.Now().After(end) {
			t.Fatal("wait_for never acquired its session")
		}
	}
	snapshot, err := store.callDir(id, callDeadline(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if ids := store.sweep(time.Now().Add(time.Hour), cfg.SessionIdle, time.Hour, nil); len(ids) != 0 {
		t.Fatalf("expired active wait: %v", ids)
	}
	if !isDir(snapshot) {
		t.Fatal("sweep removed a call snapshot while the session was active")
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	ok(t, cs, "list_directory", map[string]any{"session": id})
}

func TestSessionJobRestoresBeforeClose(t *testing.T) {
	if !have("bash") {
		t.Skip("needs bash")
	}
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cfg.DefaultTimeout = time.Second
	cfg.Shell = []string{"bash", "-c", "-o", "pipefail"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "job")
	other := startSession(t, cs, "observer")
	bash := sessionBash(t, cs, id)
	contains(t, bash("export JOB_VALUE=kept && false | true", "timeout", 30), "[exit code 1]")
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("sleep 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	out := ok(t, cs, "bash", map[string]any{"session": id, "background": true, "timeout": 60, "command": "echo value=$JOB_VALUE; false | true"})
	match := regexp.MustCompile("started background job ([0-9]+)").FindStringSubmatch(out)
	if len(match) != 2 {
		t.Fatal(out)
	}
	job := atoi(t, match[1])
	ok(t, cs, "session_close", map[string]any{"session": id})
	ok(t, cs, "wait_for", map[string]any{"session": other, "job": job, "timeout": 15})
	contains(t, ok(t, cs, "job_output", map[string]any{"session": other, "id": job, "offset": 0}), "value=kept", "exited 1")
}

func TestSessionNativeJobEnvironment(t *testing.T) {
	if runtime.GOOS != "windows" || !have("powershell") {
		t.Skip("needs Windows PowerShell")
	}
	cfg := statefulConfig(t)
	cfg.Shell = []string{"powershell", "-NoProfile", "-NonInteractive", "-Command"}
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	id := startSession(t, cs, "native job")
	out := ok(t, cs, "bash", map[string]any{"session": id, "background": true, "command": "Write-Output $env:GOMCP_SESSION; Write-Output $env:GOMCP_WORKSPACE"})
	match := regexp.MustCompile("started background job ([0-9]+)").FindStringSubmatch(out)
	if len(match) != 2 {
		t.Fatal(out)
	}
	job := atoi(t, match[1])
	ok(t, cs, "wait_for", map[string]any{"session": id, "job": job, "timeout": 15})
	contains(t, ok(t, cs, "job_output", map[string]any{"session": id, "id": job, "offset": 0}), id, filepath.Join(cfg.WorkspaceDir, id))
}

func TestSessionJobDeadlineDuringStartup(t *testing.T) {
	if !have("bash") {
		t.Skip("needs bash")
	}
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cfg.Shell = []string{"bash", "-c"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "slow startup")
	profile := filepath.Join(t.TempDir(), "profile")
	// Exercise a profile waiting on an external program. Its descendants
	// must release the log when the startup deadline stops the job.
	if err := os.WriteFile(profile, []byte("sleep 10\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	out, failed := call(t, cs, "bash", map[string]any{"session": id, "background": true, "timeout": 1, "command": "echo started"})
	if !failed || !strings.Contains(out, "deadline exceeded") {
		t.Fatalf("startup at the job deadline: %s", out)
	}
	r := newRegistry(nil, cfg)
	jobs := r.jobs.list()
	if len(jobs) != 1 {
		t.Fatalf("got %d jobs after timeout", len(jobs))
	}
	if state := r.jobs.state(t.Context(), jobs[0]); state.Running || state.Unknown {
		t.Fatalf("failed launch left job in state %s", state.Text)
	}
	if err := os.Remove(r.jobs.path(jobs[0].ID, ".log")); err != nil {
		t.Fatalf("a startup helper still holds the job log: %v", err)
	}
	calls, err := os.ReadDir(r.sessions.path(id, "calls"))
	if err != nil || len(calls) != 0 {
		t.Fatalf("restore snapshots after stopping job: %v, %v", calls, err)
	}
}

func TestSessionCloseInterruptsUnlimitedStartup(t *testing.T) {
	if !have("bash") {
		t.Skip("needs bash")
	}
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cfg.Shell = []string{"bash", "-c"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "blocked startup")
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("read -r reply\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "bash", Arguments: map[string]any{
			"session": id, "background": true, "timeout": -1, "command": "echo unexpected",
		}})
		if err == nil {
			if !res.IsError || len(res.Content) == 0 {
				err = fmt.Errorf("expected a failed handoff, got %v", res.Content)
			} else if msg, ok := res.Content[0].(*mcp.TextContent); !ok || !strings.Contains(msg.Text, "startup snapshot") {
				err = fmt.Errorf("unexpected handoff error: %v", res.Content[0])
			}
		}
		result <- err
	}()
	r := newRegistry(nil, cfg)
	for len(r.jobs.list()) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("job was never published")
		case <-time.After(10 * time.Millisecond):
		}
	}
	ok(t, cs, "session_close", map[string]any{"session": id})
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("session close left the unacknowledged job waiting")
	}
}

func TestSessionShellCommandOption(t *testing.T) {
	for _, sh := range [][]string{{"bash", "-c", "-e"}, {"bash", "-c", "-o", "pipefail"}, {"bash", "-c", "--"}} {
		if !posixShell(sh) {
			t.Errorf("missed command option in %v", sh)
		}
	}
	for _, sh := range [][]string{{"bash", "--rcfile", "-c"}, {"bash", "-c", "script"}, {"bash", "-c", "-o"}} {
		if posixShell(sh) {
			t.Errorf("accepted a shell that cannot take the wrapper as its command: %v", sh)
		}
	}
}

func TestSessionRestoreAcknowledgementDeadline(t *testing.T) {
	m := newRegistry(nil, statefulConfig(t)).jobs
	id, err := m.allocate("")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Minute)
	j := jobMeta{ID: id, Deadline: &deadline}
	marker := m.path(id, ".ready")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.waitForRestore(t.Context(), j, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late acknowledgement: %v", err)
	}
	early := deadline.Add(-time.Minute)
	if err := os.Chtimes(marker, early, early); err != nil {
		t.Fatal(err)
	}
	if err := m.waitForRestore(t.Context(), j, t.TempDir()); err != nil {
		t.Fatalf("timely acknowledgement observed after the deadline: %v", err)
	}
}

func TestUnknownJobKeepsSessionWorkspace(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cfg.SessionIdle = time.Hour
	cs := connect(t, cfg)
	id := startSession(t, cs, "unknown job")
	r := newRegistry(nil, cfg)
	number, err := r.jobs.allocate(id)
	if err != nil {
		t.Fatal(err)
	}
	// Another server knows the PID exists, but lacks its start identity.
	job := jobMeta{ID: number, PID: os.Getpid(), Backend: "pipe", AgentSession: id, Started: time.Now()}
	if err := r.jobs.save(job); err != nil {
		t.Fatal(err)
	}
	if !r.jobs.state(t.Context(), job).Unknown {
		t.Fatal("expected an unknown job")
	}
	ws := filepath.Join(cfg.WorkspaceDir, id)
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "is kept")
	busy := func(m sessionMeta) bool {
		jobs, err := r.jobs.sessionJobsInUse(t.Context(), m)
		return err != nil || len(jobs) > 0
	}
	r.sessions.sweep(time.Now().Add(2*time.Hour), time.Hour, time.Hour, busy)
	if _, err := r.sessions.load(id); err != nil || !isDir(ws) {
		t.Fatal("unknown job lost its workspace", err)
	}
	if err := os.WriteFile(r.jobs.path(number, ".exit"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	r.sessions.sweep(time.Now().Add(3*time.Hour), time.Hour, time.Hour, busy)
	if isDir(ws) {
		t.Fatal("kept an empty workspace after its job ended")
	}
}

func TestSessionRestoreWithShellTracing(t *testing.T) {
	if !have("bash") {
		t.Skip("needs bash")
	}
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-xvc"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "trace")
	bash := sessionBash(t, cs, id)
	bash("export STORED=private_test_value")
	contains(t, ok(t, cs, "session_list", map[string]any{"id": id}), "STORED")
	output := bash("echo tracing-works")
	if strings.Contains(output, "private_test_value") {
		t.Fatal("traced a stored value on restore")
	}
	contains(t, output, "+ echo tracing-works")
}

func TestWorkspaceCleanupRetriesIncompleteJobList(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cfg.SessionIdle = time.Hour
	r := newRegistry(nil, cfg)
	cs := connect(t, cfg)
	id := startSession(t, cs, "workspace")
	number, err := r.jobs.allocate(id)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(cfg.WorkspaceDir, id)
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "is kept", "job records")
	// The launcher died before publishing metadata. This reservation can
	// only hold its own workspace, including when read by a new server.
	r = newRegistry(nil, cfg)
	if _, _, err := r.jobs.activity(t.Context()); err == nil {
		t.Fatal("guest health overlooked an incomplete job record")
	}
	other := startSession(t, cs, "unrelated")
	contains(t, ok(t, cs, "session_close", map[string]any{"session": other}), "is removed")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(r.jobs.path(number, ".json"), old, old); err != nil {
		t.Fatal(err)
	}
	// An old reservation with evidence of a launch is still ambiguous.
	log := r.jobs.path(number, ".log")
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.jobs.sessionJobsInUse(t.Context(), sessionMeta{ID: id, Created: time.Now()}); err == nil {
		t.Fatal("ignored recorded ownership because of a timestamp")
	}
	// Older servers left an empty metadata file without an owner.
	if err := os.Remove(r.jobs.path(number, ".launch")); err != nil {
		t.Fatal(err)
	}
	legacyOwner := sessionMeta{ID: id, Created: old.Add(-time.Hour)}
	if _, err := r.jobs.sessionJobsInUse(t.Context(), legacyOwner); err == nil {
		t.Fatal("ignored a possibly live job")
	}
	newer := startSession(t, cs, "after legacy launch")
	contains(t, ok(t, cs, "session_close", map[string]any{"session": newer}), "is removed")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if _, err := r.jobs.sessionJobsInUse(t.Context(), legacyOwner); err != nil {
		t.Fatalf("abandoned reservation blocked its possible owner: %v", err)
	}
	busy := func(m sessionMeta) bool {
		jobs, err := r.jobs.sessionJobsInUse(t.Context(), m)
		return err != nil || len(jobs) > 0
	}
	r.sessions.sweep(time.Now().Add(2*time.Hour), cfg.SessionIdle, time.Hour, busy)
	if isDir(workspace) {
		t.Fatal("workspace cleanup did not recover")
	}
}

func TestMissingTmuxKeepsSessionWorkspace(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	id := startSession(t, cs, "tmux job")
	r := newRegistry(nil, cfg)
	n, err := r.jobs.allocate(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.jobs.save(jobMeta{ID: n, Backend: "tmux", Session: "gomcp-1", AgentSession: id, TmuxSocket: "owner"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "is kept", "background jobs")
}

func TestCloseWithIncompleteJobAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		artifacts map[string]string
		keep      bool
	}{
		{"acknowledged launch", map[string]string{".ready": ""}, true},
		{"truncated exit status", map[string]string{".ready": "", ".exit": ""}, true},
		{"invalid metadata", map[string]string{".json": "{"}, true},
		{"completed before publication", map[string]string{".ready": "", ".exit": "7\n"}, false},
		{"stateless launch", map[string]string{".launch": "", ".log": "started\n"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := statefulConfig(t)
			cfg.JobBackend = "pipe"
			cs := connect(t, cfg)
			id := startSession(t, cs, "interrupted publication")
			writer := newRegistry(nil, cfg).jobs
			n, err := writer.allocate(id)
			if err != nil {
				t.Fatal(err)
			}
			for ext, data := range tc.artifacts {
				if err := os.WriteFile(writer.path(n, ext), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(writer.path(n, ".json"), old, old); err != nil {
				t.Fatal(err)
			}
			observer := connect(t, cfg)
			out := ok(t, observer, "session_close", map[string]any{"session": id})
			ws := filepath.Join(cfg.WorkspaceDir, id)
			if tc.keep {
				contains(t, out, "is kept", "cleanup will retry")
				if !isDir(ws) {
					t.Fatal("removed a workspace whose job might still be running")
				}
			} else {
				contains(t, out, "is removed")
				if _, err := os.Stat(ws); !os.IsNotExist(err) {
					t.Fatalf("expected workspace removal: %v", err)
				}
			}
		})
	}
}

func TestNonemptyWorkspaceStillKeptAfterRecordRetires(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.SessionIdle = time.Hour
	cs := connect(t, cfg)
	id := startSession(t, cs, "keep workspace")
	ws := filepath.Join(cfg.WorkspaceDir, id)
	file := filepath.Join(ws, "result")
	if err := os.WriteFile(file, []byte("result"), 0600); err != nil {
		t.Fatal(err)
	}
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "is kept")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	store := newRegistry(nil, cfg).sessions
	store.sweep(time.Now().Add(2*time.Hour), cfg.SessionIdle, time.Hour, nil)
	if _, err := os.Stat(store.path(id)); !os.IsNotExist(err) {
		t.Fatalf("session record did not retire: %v", err)
	}
	if !isDir(ws) {
		t.Fatal("retiring the record removed the previously kept workspace")
	}
}

func TestReleasedWorkspaceIsNotRemovedAgain(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.SessionIdle = -1
	cs := connect(t, cfg)
	id := startSession(t, cs, "workspace")
	contains(t, ok(t, cs, "session_close", map[string]any{"session": id}), "is removed")
	ws := filepath.Join(cfg.WorkspaceDir, id)
	if err := os.Mkdir(ws, 0700); err != nil {
		t.Fatal(err)
	}
	newRegistry(nil, cfg).sessions.sweep(time.Now(), 0, time.Hour, nil)
	if !isDir(ws) {
		t.Fatal("sweep removed a replacement directory")
	}
}

func TestSessionLogicalDirectoryAndCombinedShellFlags(t *testing.T) {
	if !have("bash") {
		t.Skip("needs bash")
	}
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-ce"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "logical directory")
	bash := sessionBash(t, cs, id)
	bash("export SAVED_FLAG_VALUE=remembered")
	contains(t, bash("echo saved=$SAVED_FLAG_VALUE"), "saved=remembered")

	ws := filepath.Join(cfg.WorkspaceDir, id)
	parent := t.TempDir()
	alias := filepath.Join(parent, "alias")
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", alias, ws).CombinedOutput(); err != nil {
			t.Fatalf("making a junction: %s (%v)", out, err)
		}
	} else if err := os.Symlink(ws, alias); err != nil {
		t.Fatal(err)
	}
	contains(t, bash("cd -L "+shellQuote(filepath.ToSlash(alias))), "session cwd")
	r := newRegistry(nil, cfg)
	m, err := r.sessions.load(id)
	if err != nil || filepath.Base(m.Cwd) != filepath.Base(alias) {
		t.Fatalf("saved cwd %q, want %q (%v)", m.Cwd, alias, err)
	}
	// Windows can expand an 8.3 component of the temp path. Check which
	// parent the next shell actually reaches through the saved alias.
	if err := os.WriteFile(filepath.Join(parent, "parent-marker"), []byte("logical parent\n"), 0600); err != nil {
		t.Fatal(err)
	}
	contains(t, bash("cd .. && cat parent-marker"), "logical parent", "[exit code 0]")
}
