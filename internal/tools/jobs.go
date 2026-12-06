package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Background jobs.
//
// A job is a command started by `bash` with background set. With tmux
// installed (Unix), each job runs in its own session on a private tmux
// server (`tmux -L <socket>`), so a person can attach and watch, the job
// takes interactive input (REPLs, msfconsole, ssh) and it survives the MCP
// session that started it. Without tmux (and on Windows) a job is a plain
// child process with a stdin pipe; it cannot be attached to and takes input
// only from the gomcp process that started it.
//
// State lives in files under the jobs directory, so every gomcp process of
// the same user and data directory (stdio sessions over SSH, the HTTP
// service) sees the same jobs:
//
//	<id>.json  metadata   <id>.log  raw terminal output
//	<id>.exit  exit code  <id>.read offset of the last job_output read
//	<id>.expired  the time limit, once the job was stopped for passing it
//	next       the next job id

// jobMeta is a job's <id>.json.
type jobMeta struct {
	ID      int    `json:"id"`
	Command string `json:"command"`
	Cwd     string `json:"cwd"`
	Backend string `json:"backend"` // tmux or pipe
	Session string `json:"session,omitempty"`
	// Pane is the tmux pane the job's command runs in (e.g. %3). A person
	// may split the window or open more; the job is this pane, not the
	// active one. Empty in jobs started by older versions.
	Pane string `json:"pane,omitempty"`
	PID  int    `json:"pid"` // process group leader
	// StartID identifies the pipe job's process beyond its PID (its start
	// time), so a reused PID is not taken for the job. Empty if unknown.
	StartID string    `json:"start_id,omitempty"`
	Started time.Time `json:"started"`
	// Deadline is when the job is stopped if it is still running; nil for
	// no limit (and in jobs started by versions without time limits).
	Deadline *time.Time `json:"deadline,omitempty"`
}

// limit is the job's time limit, or 0 for none.
func (j jobMeta) limit() time.Duration {
	if j.Deadline == nil {
		return 0
	}
	return j.Deadline.Sub(j.Started).Round(time.Second)
}

// tmuxPane and tmuxSession are exact tmux targets for a job's session.
// A bare name would fall back to a prefix match: once gomcp-1 is gone,
// "-t gomcp-1" would reach gomcp-10.
func tmuxPane(session string) string    { return "=" + session + ":" }
func tmuxSession(session string) string { return "=" + session }

// tmuxOwner is the session option that marks a tmux session as a job's
// (see ownerMark): other gomcp processes (other data directories) on the
// same tmux socket use the same session names for their own jobs.
const tmuxOwner = "@gomcp-job"

// ownerMark is the tmuxOwner value of this gomcp's job id: a hash of the
// job's exit file, whose path names the data directory. A hash, not the
// path: without a UTF-8 locale (a systemd service, say) tmux prints each
// non-ASCII byte as "_", and the mark must read back as it was written.
func (m *jobManager) ownerMark(id int) string {
	sum := sha256.Sum256([]byte(m.path(id, ".exit")))
	return hex.EncodeToString(sum[:16])
}

// noHash rewrites a shell command passed to tmux where tmux expands it as a
// format (pipe-pane): "#" starts a format there, so a path with
// "C#Projects" would become "C0rojects". Every "#" in cmd must be inside
// single quotes (shellQuote); each is produced by printf instead, which
// works on every tmux version, unlike doubling it.
func noHash(cmd string) string {
	if !strings.Contains(cmd, "#") {
		return cmd
	}
	return `h=$(printf '\043'); ` + strings.ReplaceAll(cmd, "#", `'"$h"'`)
}

// tmuxArg protects an argument from tmux's command parser, which takes a
// trailing ";" for the end of a command (and turns a trailing "\;" into ";"):
// "echo hi;" would run, or be typed, as "echo hi".
func tmuxArg(s string) string {
	if strings.HasSuffix(s, ";") {
		return s[:len(s)-1] + `\;`
	}
	return s
}

// paneTarget is the tmux target of the job's own pane. Pane ids restart
// on a new tmux server, so callers must have checked (with state) that
// the pane still belongs to the job's session before they act on it.
func (j jobMeta) paneTarget() string {
	if j.Pane != "" {
		return j.Pane
	}
	return tmuxPane(j.Session)
}

// tmuxNoSession reports whether a failed tmux command failed because the
// session or pane (or the whole tmux server) does not exist, as opposed to
// a timeout, a cancelled request, a permission error or a broken tmux.
func tmuxNoSession(err error) bool {
	msg := err.Error()
	// "is not installed": without tmux its sessions are unreachable too.
	for _, s := range []string{"can't find session", "can't find pane", "no server running", "server exited unexpectedly", "is not installed"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	// "error connecting to <socket> (<reason>)": only a missing socket or
	// a dead server means no session; Permission denied and the like do not.
	return strings.Contains(msg, "error connecting to") &&
		(strings.Contains(msg, "(No such file or directory)") || strings.Contains(msg, "(Connection refused)"))
}

type jobManager struct {
	dir    string
	socket string // tmux -L name
	tmux   bool
	shell  []string
	keep   int // finished jobs to keep
	// grace is how long a job past its deadline has to end after SIGTERM
	// before it is sent SIGKILL.
	grace time.Duration

	mu    sync.Mutex
	pipes map[int]*pipeJob // pipe jobs started by this process

	// afterExitRead, when set by a test, runs between state's first read
	// of a job's exit file and its look at the job's process.
	afterExitRead func()
}

type pipeJob struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	busy  atomic.Bool // a write to stdin is still waiting for the job to read
}

// pipeInputWait is how long job_input waits for a pipe job to take its
// input before it returns.
var pipeInputWait = 5 * time.Second

// write sends s to the job's stdin without hanging the call: a job that
// does not read its input (a server) blocks the write once the pipe buffer
// is full, and a write cannot be interrupted on every platform. The write
// goes on in the background; the call returns after pipeInputWait or when
// ctx ends, and later input is refused until the job has read it.
func (p *pipeJob) write(ctx context.Context, s string) error {
	if !p.busy.CompareAndSwap(false, true) {
		return errors.New("the job has not read its earlier input yet (its stdin is full); try again later")
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(p.stdin, s)
		p.busy.Store(false)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("writing to the job: %w", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("the job is not reading its input; it gets the rest when it reads (%w)", ctx.Err())
	case <-time.After(pipeInputWait):
		return fmt.Errorf("the job did not read its input within %s (its stdin is full); it gets the rest when it reads", pipeInputWait)
	}
}

func newJobManager(dir, socket, backend string, shell []string) *jobManager {
	// Absolute: a tmux job's wrapper writes its exit file after changing to
	// the job's directory, the pipe-pane log is written from the tmux
	// server's directory, and ownerMark must tell apart gomcp processes
	// that were given the same relative data directory from different places.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	useTmux := runtime.GOOS != "windows" && have("tmux")
	if backend == "pipe" {
		useTmux = false
	}
	return &jobManager{
		dir:    dir,
		socket: socket,
		tmux:   useTmux,
		shell:  shell,
		keep:   50,
		grace:  10 * time.Second,
		pipes:  map[int]*pipeJob{},
	}
}

func (m *jobManager) path(id int, ext string) string {
	return filepath.Join(m.dir, strconv.Itoa(id)+ext)
}

// attachHint tells a person how to watch a tmux job.
func (m *jobManager) attachHint(j jobMeta) string {
	if j.Backend != "tmux" {
		return ""
	}
	// Quoted: zsh (the default shell on Kali and macOS) expands a word
	// that starts with = to a command's path.
	return fmt.Sprintf("tmux -L %s attach -t '%s'", m.socket, tmuxSession(j.Session))
}

// allocate reserves the next job id by creating its metadata file.
func (m *jobManager) allocate() (int, error) {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return 0, err
	}
	next := 1
	if b, err := os.ReadFile(filepath.Join(m.dir, "next")); err == nil {
		next, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	// Never go below the jobs that exist, even if next was unreadable.
	next = max(next, m.maxID()+1, 1)
	for id := next; id < next+10000; id++ {
		f, err := os.OpenFile(m.path(id, ".json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		f.Close()
		// Write and rename, so another process never reads a torn file.
		tmp := filepath.Join(m.dir, fmt.Sprintf("next.%d.tmp", id))
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(id+1)), 0o600); err == nil {
			if os.Rename(tmp, filepath.Join(m.dir, "next")) != nil {
				_ = os.Remove(tmp)
			}
		}
		return id, nil
	}
	return 0, errors.New("no free job id")
}

func (m *jobManager) save(j jobMeta) error {
	b, _ := json.MarshalIndent(j, "", "  ")
	return os.WriteFile(m.path(j.ID, ".json"), b, 0o600)
}

func (m *jobManager) load(id int) (jobMeta, error) {
	var j jobMeta
	b, err := os.ReadFile(m.path(id, ".json"))
	if errors.Is(err, os.ErrNotExist) {
		return j, fmt.Errorf("no job %d (job_list shows the jobs)", id)
	}
	if err != nil {
		return j, err
	}
	if err := json.Unmarshal(b, &j); err != nil || j.ID != id {
		return j, fmt.Errorf("job %d: unreadable metadata", id)
	}
	return j, nil
}

func (m *jobManager) tmuxCmd(ctx context.Context, args ...string) (string, error) {
	return output(ctx, runOpts{Timeout: 10 * time.Second}, "tmux", append([]string{"-L", m.socket}, args...)...)
}

// start launches command in the background. A positive limit is the time
// it may run before expire stops it; 0 is no limit.
func (m *jobManager) start(ctx context.Context, command, cwd string, limit time.Duration) (jobMeta, error) {
	// Absolute, so a tmux job (which changes to it from its pane's own
	// start directory) and a pipe job resolve it the same way.
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return jobMeta{}, fmt.Errorf("cwd %s is not a directory", cwd)
	}
	id, err := m.allocate()
	if err != nil {
		return jobMeta{}, fmt.Errorf("allocating a job: %w", err)
	}
	j := jobMeta{ID: id, Command: command, Cwd: cwd, Started: time.Now().UTC()}
	if limit > 0 {
		d := j.Started.Add(limit)
		j.Deadline = &d
	}
	if m.tmux {
		err = m.startTmux(ctx, &j)
	} else {
		err = m.startPipe(&j)
	}
	if err != nil {
		m.removeFiles(id)
		return jobMeta{}, err
	}
	if err := m.save(j); err != nil {
		return j, err
	}
	m.prune(ctx)
	return j, nil
}

// startTmux runs the command in a new session. The pane first waits on a
// tmux channel, so pipe-pane is recording before the command prints
// anything; the wrapper then changes to the job's directory (in the shell,
// not with new-session -c, which tmux expands as a format: "#" in a path
// would change it), runs the command and records its exit code.
func (m *jobManager) startTmux(ctx context.Context, j *jobMeta) error {
	j.Backend, j.Session = "tmux", fmt.Sprintf("gomcp-%d", j.ID)
	channel := fmt.Sprintf("gomcp-go-%d", j.ID)
	script := `tmux wait-for "$1"; exitf="$2"; cd -- "$3" || { echo 1 > "$exitf"; exit 1; }; shift 3; "$@"; echo $? > "$exitf"`
	args := []string{
		"-f", os.DevNull, "start-server", ";",
		"set-option", "-g", "remain-on-exit", "on", ";",
		"set-option", "-g", "history-limit", "100000", ";",
		"new-session", "-d", "-s", j.Session, "-x", "200", "-y", "50",
	}
	cmd := []string{"sh", "-c", script, "sh", channel, m.path(j.ID, ".exit"), j.Cwd}
	cmd = append(append(cmd, m.shell...), j.Command)
	for _, a := range cmd {
		args = append(args, tmuxArg(a))
	}
	// Marked as this job's in the same command list, so the mark is there
	// whenever the session is. tmux skips the rest of the list when
	// new-session fails, so a session of the same name that belongs to
	// another gomcp ("duplicate session") is not marked.
	args = append(args, ";", "set-option", "-t", tmuxPane(j.Session), tmuxOwner, m.ownerMark(j.ID))
	// Once the session exists, end it on any later failure: the job is not
	// recorded, so nothing may be left running. That includes a timeout or a
	// cancelled request, after which the server may still have created it.
	// Only a session marked as this job's is ended. context.WithoutCancel:
	// this must happen even if the request was cancelled.
	abandon := func() {
		actx := context.WithoutCancel(ctx)
		if m.ownSession(actx, *j) {
			_, _ = m.tmuxCmd(actx, "kill-session", "-t", tmuxSession(j.Session))
		}
	}
	for attempt := 1; ; attempt++ {
		_, err := m.tmuxCmd(ctx, args...)
		if err == nil {
			break
		}
		// The tmux server exits once its last session is gone (say, the
		// job just removed); a client that reaches it then is told so, and
		// the next one starts a new server.
		if attempt < 3 && ctx.Err() == nil && strings.Contains(err.Error(), "server exited unexpectedly") {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		abandon()
		return fmt.Errorf("starting tmux session: %w", err)
	}
	// The job's own pane, before anyone can add another to the session.
	// Fields are separated by spaces: without a UTF-8 locale tmux prints a
	// tab (as any control or non-ASCII byte) as "_".
	ids, err := m.tmuxCmd(ctx, "display-message", "-p", "-t", tmuxPane(j.Session), "#{pane_id} #{pane_pid}")
	if f := strings.Fields(ids); err == nil && len(f) == 2 && strings.HasPrefix(f[0], "%") {
		j.Pane = f[0]
		j.PID, _ = strconv.Atoi(f[1])
	} else {
		abandon()
		if err == nil {
			err = fmt.Errorf("unexpected reply %q", ids)
		}
		return fmt.Errorf("finding the job's pane: %w", err)
	}
	logCmd := noHash("cat >> " + shellQuote(m.path(j.ID, ".log")))
	if _, err := m.tmuxCmd(ctx, "pipe-pane", "-o", "-t", j.Pane, logCmd); err != nil {
		abandon()
		return fmt.Errorf("recording output: %w", err)
	}
	if _, err := m.tmuxCmd(ctx, "wait-for", "-S", channel); err != nil {
		abandon()
		return fmt.Errorf("releasing the job: %w", err)
	}
	return nil
}

// startPipe runs the command as a child process writing to the log file.
func (m *jobManager) startPipe(j *jobMeta) error {
	j.Backend = "pipe"
	// Not O_APPEND: MSYS programs (Git Bash) cannot write to an append-only
	// handle on Windows, and the file is new anyway.
	logf, err := os.OpenFile(m.path(j.ID, ".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(m.shell[0], append(append([]string{}, m.shell[1:]...), j.Command)...)
	cmd.Dir = j.Cwd
	cmd.Stdout, cmd.Stderr = logf, logf
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		logf.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		logf.Close()
		return err
	}
	logf.Close() // the child has its own copy
	j.PID = cmd.Process.Pid
	j.StartID, _ = processStartID(j.PID)
	m.mu.Lock()
	m.pipes[j.ID] = &pipeJob{cmd: cmd, stdin: stdin}
	m.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		_ = os.WriteFile(m.path(j.ID, ".exit"), []byte(strconv.Itoa(code)+"\n"), 0o600)
		m.mu.Lock()
		delete(m.pipes, j.ID)
		m.mu.Unlock()
	}()
	return nil
}

// jobState is a job's status for display.
type jobState struct {
	Running bool
	// Unknown is set when the state could not be determined (tmux timed
	// out, the request was cancelled, or a PID cannot be verified). Such a
	// job is never signalled, prune never removes it and waiting does not
	// take it for ended. job_kill with remove deletes a pipe job's files
	// (touching no process) and refuses a tmux job.
	Unknown bool
	Exit    *int   // set when the exit code is known
	PID     int    // the process group to signal while Running
	Text    string // e.g. "running", "exited 0", "killed"
}

// state is the job's status, saying so when the job was stopped at its
// time limit.
func (m *jobManager) state(ctx context.Context, j jobMeta) jobState {
	st := m.endState(ctx, j)
	if !st.Running && !st.Unknown {
		if b, err := os.ReadFile(m.path(j.ID, ".expired")); err == nil {
			st.Text += "; stopped at its time limit of " + strings.TrimSpace(string(b))
		}
	}
	return st
}

// endState is the job's status from its exit file, or else from tmux or
// the process table.
func (m *jobManager) endState(ctx context.Context, j jobMeta) jobState {
	if st, ok := m.exitState(j); ok {
		return st
	}
	if m.afterExitRead != nil {
		m.afterExitRead()
	}
	st := m.liveState(ctx, j)
	if !st.Running {
		// The job may have recorded its exit code and ended after the
		// read above: look again before reporting it ended without one,
		// or in an unknown state when tmux did not answer.
		if xs, ok := m.exitState(j); ok {
			return xs
		}
	}
	return st
}

// exitState reads the exit code the job recorded when it ended.
func (m *jobManager) exitState(j jobMeta) (jobState, bool) {
	b, err := os.ReadFile(m.path(j.ID, ".exit"))
	if err != nil {
		return jobState{}, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return jobState{}, false
	}
	return jobState{Exit: &code, Text: fmt.Sprintf("exited %d", code)}, true
}

// liveState asks tmux or the process table about a job that has not
// recorded an exit code.
func (m *jobManager) liveState(ctx context.Context, j jobMeta) jobState {
	switch j.Backend {
	case "tmux":
		owned, dead, pid, err := m.pane(ctx, j)
		switch {
		case err != nil:
			if ctx.Err() == nil && tmuxNoSession(err) {
				return jobState{Text: "gone (its tmux session no longer exists)"}
			}
			return jobState{Unknown: true, Text: fmt.Sprintf("unknown (asking tmux failed: %v)", err)}
		case !owned:
			return jobState{Text: "gone (its tmux session no longer exists)"}
		case dead:
			return jobState{Text: "ended (killed by a signal)"}
		}
		return jobState{Running: true, PID: pid, Text: "running"}
	default:
		m.mu.Lock()
		_, mine := m.pipes[j.ID]
		m.mu.Unlock()
		if mine {
			return jobState{Running: true, PID: j.PID, Text: "running"}
		}
		if !processAlive(j.PID) {
			return jobState{Text: "ended (exit code unknown)"}
		}
		// The process that started the job has exited, so the job's PID
		// may now belong to an unrelated program: trust it only if the
		// process's start time still matches.
		id, ok := processStartID(j.PID)
		switch {
		case ok && j.StartID != "" && id == j.StartID:
			return jobState{Running: true, PID: j.PID, Text: "running (started by another gomcp process: no input)"}
		case ok && j.StartID != "":
			return jobState{Text: "ended (exit code unknown)"}
		}
		return jobState{Unknown: true, Text: fmt.Sprintf("unknown (started by another gomcp process; process %d exists but may not be this job)", j.PID)}
	}
}

// pane asks tmux about a tmux job's own pane. owned is false when the pane
// is gone or is no longer the job's: pane ids restart with the tmux server,
// and a later server (shared by another gomcp, say) may give the same id,
// or even the same session name, to another job. For a missing target
// display-message may also succeed with empty fields. Jobs recorded before
// pane ids were kept are matched by session name alone.
func (m *jobManager) pane(ctx context.Context, j jobMeta) (owned, dead bool, pid int, err error) {
	// Space-separated, as in startTmux: no field holds a space (a session
	// name that did would not be the job's anyway).
	out, err := m.tmuxCmd(ctx, "display-message", "-p", "-t", j.paneTarget(), "#{session_name} #{pane_dead} #{pane_pid}")
	if err != nil {
		return false, false, 0, err
	}
	f := strings.Fields(out)
	if len(f) != 3 || f[0] != j.Session {
		return false, false, 0, nil
	}
	pid, _ = strconv.Atoi(f[2])
	if j.Pane != "" {
		if pid != j.PID {
			return false, false, 0, nil
		}
	} else if mark, ok := m.sessionMark(ctx, j); ok && mark != m.ownerMark(j.ID) {
		// Recorded before pane ids were kept: matched by name, unless the
		// session is marked as another job's.
		return false, false, 0, nil
	}
	return true, f[1] == "1", pid, nil
}

// sessionMark returns the tmuxOwner mark of the job's session; ok is false
// when it cannot be read (no such session, or a session that is unmarked:
// one started by an older gomcp).
func (m *jobManager) sessionMark(ctx context.Context, j jobMeta) (mark string, ok bool) {
	out, err := m.tmuxCmd(ctx, "show-options", "-v", "-t", tmuxPane(j.Session), tmuxOwner)
	return strings.TrimRight(out, "\r\n"), err == nil
}

// ownSession reports whether the job's session exists and is marked as
// this job's.
func (m *jobManager) ownSession(ctx context.Context, j jobMeta) bool {
	mark, ok := m.sessionMark(ctx, j)
	return ok && mark == m.ownerMark(j.ID)
}

// ownPane checks that the job's pane still exists and is the job's.
func (m *jobManager) ownPane(ctx context.Context, j jobMeta) error {
	owned, _, _, err := m.pane(ctx, j)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("job %d: its tmux session no longer exists", j.ID)
	}
	return nil
}

// outputOpts selects what jobOutput returns.
type outputOpts struct {
	Offset *int64         // read from here; nil continues after the last read
	Wait   time.Duration  // wait up to this long for new output, a match or the end
	Until  *regexp.Regexp // stop waiting once new output matches
	Screen bool           // return the visible tmux screen instead
	Max    int
}

// output returns the job's new output with a status header.
func (m *jobManager) output(ctx context.Context, j jobMeta, o outputOpts) (string, error) {
	if o.Screen {
		if j.Backend != "tmux" {
			return "", errors.New("screen needs a tmux job")
		}
		if err := m.ownPane(ctx, j); err != nil {
			return "", err
		}
		scr, err := m.tmuxCmd(ctx, "capture-pane", "-p", "-J", "-t", j.paneTarget())
		if err != nil {
			return "", err
		}
		st := m.state(ctx, j)
		return fmt.Sprintf("[job %d: %s; visible screen]\n%s", j.ID, st.Text, strings.TrimRight(scr, "\n")), nil
	}

	logPath := m.path(j.ID, ".log")
	start := int64(0)
	if o.Offset != nil {
		start = max(*o.Offset, 0)
	} else if b, err := os.ReadFile(m.path(j.ID, ".read")); err == nil {
		start, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	// Without Until, waiting ends once new output has arrived and been
	// quiet for settle, so a REPL's reply is returned whole.
	const settle = 500 * time.Millisecond
	deadline := time.Now().Add(o.Wait)
	var (
		data      []byte
		size      int64
		skipped   int64
		st        jobState
		matched   bool
		lastSize  int64 = -1
		lastGrown time.Time
	)
	for {
		st = m.state(ctx, j) // before reading, so the final output is included
		if !st.Running && j.Backend == "tmux" {
			m.settleLog(ctx, j)
		}
		var err error
		data, size, skipped, err = readFrom(logPath, start, int64(o.Max)*4)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		now := time.Now()
		if size != lastSize {
			lastSize, lastGrown = size, now
		}
		if o.Until != nil && o.Until.MatchString(cleanTerminal(data)) {
			matched = true
		}
		quiet := o.Until == nil && len(data) > 0 && now.Sub(lastGrown) >= settle
		// An unknown state is not an end: keep waiting for output.
		ended := !st.Running && !st.Unknown
		if matched || quiet || ended || !now.Before(deadline) || ctx.Err() != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = os.WriteFile(m.path(j.ID, ".read"), []byte(strconv.FormatInt(size, 10)), 0o600)

	text := cleanTerminal(data)
	header := fmt.Sprintf("[job %d: %s; output bytes %d-%d", j.ID, st.Text, start, size)
	if skipped > 0 {
		header += fmt.Sprintf(", first %d new bytes skipped", skipped)
	}
	if o.Until != nil {
		if matched {
			header += "; wait_for matched"
		} else if st.Running || st.Unknown {
			header += "; wait_for not matched yet"
		}
	}
	header += fmt.Sprintf("; next offset %d]", size)
	if text == "" {
		text = "(no new output)"
	}
	return header + "\n" + clip(strings.TrimRight(text, "\n"), o.Max), nil
}

// settleLog waits until a finished tmux job's last output is in its log.
// The wrapper writes the exit file as soon as the command exits, but the
// output it printed last still travels from the pane through the tmux
// server to the pipe-pane process that appends it to the log. Once both
// files have been quiet for a moment, it has arrived. A job that ended a
// while ago costs nothing.
func (m *jobManager) settleLog(ctx context.Context, j jobMeta) {
	const quiet = 300 * time.Millisecond
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		settled := true
		for _, ext := range []string{".exit", ".log"} {
			if st, err := os.Stat(m.path(j.ID, ext)); err == nil && time.Since(st.ModTime()) < quiet {
				settled = false
			}
		}
		if settled {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readFrom reads path from offset to its end, keeping at most the last
// limit bytes. It returns the data, the file size and how many bytes it
// skipped.
func readFrom(path string, offset, limit int64) ([]byte, int64, int64, error) {
	// Opening a named pipe would block until a writer comes.
	if st, err := os.Stat(path); err == nil && !st.Mode().IsRegular() {
		return nil, 0, 0, fmt.Errorf("%s is a %s, not a regular file", path, fileType(st.Mode()))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	size := st.Size()
	if offset > size {
		offset = size
	}
	var skipped int64
	if size-offset > limit {
		skipped = size - offset - limit
		offset = size - limit
	}
	buf := make([]byte, size-offset)
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, size, skipped, err
	}
	return buf[:n], size, skipped, nil
}

// tmuxKey accepts tmux key names: C-c, M-x, Enter, Escape, Up, F1, ...
var tmuxKey = regexp.MustCompile(`^([CMS]-)*[A-Za-z0-9]+$|^[[:punct:]]$`)

// input types text into the job, optionally followed by Enter, then keys.
func (m *jobManager) input(ctx context.Context, j jobMeta, text string, enter bool, keys []string) error {
	for _, k := range keys {
		if !tmuxKey.MatchString(k) {
			return fmt.Errorf("%q is not a key name such as C-c, C-d, Enter, Escape, Tab, Up or F1", k)
		}
	}
	switch st := m.state(ctx, j); {
	case st.Unknown:
		return fmt.Errorf("job %d may still be running, but its state is %s; try again", j.ID, st.Text)
	case !st.Running:
		return fmt.Errorf("job %d is not running (%s)", j.ID, st.Text)
	}
	if j.Backend == "tmux" {
		if text != "" {
			if _, err := m.tmuxCmd(ctx, "send-keys", "-t", j.paneTarget(), "-l", "--", tmuxArg(text)); err != nil {
				return err
			}
		}
		if enter {
			if _, err := m.tmuxCmd(ctx, "send-keys", "-t", j.paneTarget(), "Enter"); err != nil {
				return err
			}
		}
		if len(keys) > 0 {
			args := []string{"send-keys", "-t", j.paneTarget()}
			for _, k := range keys {
				args = append(args, tmuxArg(k)) // the key ";"
			}
			if _, err := m.tmuxCmd(ctx, args...); err != nil {
				return err
			}
		}
		return nil
	}

	m.mu.Lock()
	p := m.pipes[j.ID]
	m.mu.Unlock()
	if p == nil {
		return fmt.Errorf("job %d was started by another gomcp process; without tmux only that process can send it input", j.ID)
	}
	if text != "" || enter {
		if enter {
			text += "\n"
		}
		if err := p.write(ctx, text); err != nil {
			return err
		}
	}
	for _, k := range keys {
		switch k {
		case "C-c":
			if err := signalGroup(j.PID, "INT"); err != nil {
				return err
			}
		case "C-d":
			p.stdin.Close()
		case "Enter":
			if err := p.write(ctx, "\n"); err != nil {
				return err
			}
		default:
			return fmt.Errorf("key %s needs a tmux job; without tmux only C-c, C-d and Enter work", k)
		}
	}
	return nil
}

var signals = []string{"INT", "TERM", "KILL", "HUP", "QUIT", "USR1", "USR2"}

// kill signals the job's process group and waits briefly for it to end.
func (m *jobManager) kill(ctx context.Context, j jobMeta, sig string, remove bool) (string, error) {
	sig = strings.TrimPrefix(strings.ToUpper(sig), "SIG")
	if sig == "" {
		sig = "TERM"
	}
	if !containsStr(signals, sig) {
		return "", fmt.Errorf("signal must be one of %s", strings.Join(signals, ", "))
	}
	st := m.state(ctx, j)
	if st.Unknown {
		// Never signal a process that may not be the job. A pipe job's
		// record can still be removed: that deletes only its files and
		// touches no process. A tmux job is left alone until tmux answers.
		msg := fmt.Sprintf("job %d is in an %s state: not signalled", j.ID, st.Text)
		if !remove || j.Backend == "tmux" {
			return "", errors.New(msg + " or removed")
		}
		m.removeFiles(j.ID)
		return msg + "; removed its record and output (its process, if any, was not touched)", nil
	}
	msg := ""
	if st.Running {
		if err := signalGroup(st.PID, sig); err != nil {
			return "", fmt.Errorf("signalling job %d: %w", j.ID, err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if st = m.state(ctx, j); !st.Running {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		msg = fmt.Sprintf("sent SIG%s to job %d; now %s", sig, j.ID, st.Text)
		if st.Running {
			msg += " (try signal KILL)"
		}
	} else {
		msg = fmt.Sprintf("job %d is not running (%s)", j.ID, st.Text)
	}
	if remove {
		if st.Running || st.Unknown {
			return msg, errors.New(msg + "; not removed while it may still run")
		}
		m.removeJob(ctx, j)
		msg += "; removed its session and output"
	}
	return msg, nil
}

func (m *jobManager) removeJob(ctx context.Context, j jobMeta) {
	// Only the job's own session is ended: one of the same name may belong
	// to another gomcp on the same tmux socket. Its mark says so even when
	// the job's pane was closed and a pane a person added remains; a job
	// from before sessions were marked is matched by its pane.
	if j.Backend == "tmux" && (m.ownSession(ctx, j) || m.ownPane(ctx, j) == nil) {
		_, _ = m.tmuxCmd(ctx, "kill-session", "-t", tmuxSession(j.Session))
	}
	m.removeFiles(j.ID)
}

func (m *jobManager) removeFiles(id int) {
	for _, ext := range []string{".log", ".exit", ".read", ".expired", ".json"} {
		_ = os.Remove(m.path(id, ext))
	}
}

// list returns every job, oldest first.
func (m *jobManager) list() []jobMeta {
	entries, _ := os.ReadDir(m.dir)
	var jobs []jobMeta
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		id, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		if j, err := m.load(id); err == nil {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].ID < jobs[b].ID })
	return jobs
}

// maxID is the highest job id with a metadata file, or 0.
func (m *jobManager) maxID() int {
	entries, _ := os.ReadDir(m.dir)
	top := 0
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			if id, err := strconv.Atoi(name); err == nil {
				top = max(top, id)
			}
		}
	}
	return top
}

// prune removes the oldest finished jobs beyond m.keep. Only jobs known to
// have finished count: a job whose state could not be read (tmux timed out,
// the request was cancelled) is kept.
func (m *jobManager) prune(ctx context.Context) {
	var finished []jobMeta
	for _, j := range m.list() {
		if ctx.Err() != nil {
			return
		}
		if st := m.state(ctx, j); !st.Running && !st.Unknown {
			finished = append(finished, j)
		}
	}
	if ctx.Err() != nil {
		return
	}
	for i := 0; i < len(finished)-m.keep; i++ {
		m.removeJob(ctx, finished[i])
	}
}

// watch stops jobs that pass their deadline, checking every interval
// until ctx ends. Every gomcp process that runs it covers the jobs of its
// data directory, whichever process started them; stopping a job twice is
// harmless.
func (m *jobManager) watch(ctx context.Context, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		for _, j := range m.expire(ctx) {
			log.Info("stopped a background job at its time limit", "job", j.ID, "limit", FormatDuration(j.limit()), "command", clip(j.Command, 200))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// expire stops the running jobs that are past their deadline and returns
// them: SIGTERM to each job's process group, then SIGKILL to those still
// running after m.grace. A job whose state is unknown is left for a later
// check: it is never signalled (see jobState).
func (m *jobManager) expire(ctx context.Context) []jobMeta {
	now := time.Now()
	var stopped []jobMeta
	groups := map[int]int{} // job id: the process group signalled
	for _, j := range m.list() {
		if ctx.Err() != nil {
			return stopped
		}
		if j.Deadline == nil || now.Before(*j.Deadline) {
			continue
		}
		st := m.endState(ctx, j)
		if !st.Running || st.Unknown {
			continue
		}
		// Marked first, so whoever sees the job end learns why.
		marker := m.path(j.ID, ".expired")
		if err := os.WriteFile(marker, []byte(FormatDuration(j.limit())+"\n"), 0o600); err != nil {
			continue
		}
		if err := signalGroup(st.PID, "TERM"); err != nil {
			_ = os.Remove(marker)
			continue
		}
		stopped = append(stopped, j)
		groups[j.ID] = st.PID
	}
	// The group is checked as well as the job: a program that ignores TERM
	// can outlive the job's shell, and a tmux pane then reads as ended.
	alive := func(j jobMeta) bool {
		if st := m.endState(ctx, j); st.Running && !st.Unknown {
			return true
		}
		return groupAlive(groups[j.ID])
	}
	// Wait m.grace for TERM, then send KILL and wait a little longer, so
	// the jobs have ended (and a pipe job's exit is recorded) on return.
	running, end, killed := stopped, time.Now().Add(m.grace), false
	for ctx.Err() == nil {
		var still []jobMeta
		for _, j := range running {
			if alive(j) {
				still = append(still, j)
			}
		}
		if running = still; len(running) == 0 {
			break
		}
		if !time.Now().Before(end) {
			if killed {
				break
			}
			for _, j := range running {
				_ = signalGroup(groups[j.ID], "KILL")
			}
			killed, end = true, time.Now().Add(3*time.Second)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return stopped
}

// shellQuote quotes s for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var (
	ansiCSI   = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	ansiOSC   = regexp.MustCompile(`\x1b\][^\x07\x1b]*(\x07|\x1b\\)`)
	ansiOther = regexp.MustCompile(`\x1b[()][0-9A-Za-z]|\x1b[@-Z\\^_=>78]`)
)

// cleanTerminal turns raw terminal output into plain text: escape
// sequences are removed, backspaces applied, and a carriage return keeps
// only what was written after it on that line.
func cleanTerminal(b []byte) string {
	s := ansiOSC.ReplaceAllString(string(b), "")
	s = ansiCSI.ReplaceAllString(s, "")
	s = ansiOther.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if k := strings.LastIndexByte(strings.TrimRight(l, "\r"), '\r'); k >= 0 {
			l = l[k+1:]
		}
		l = strings.TrimRight(l, "\r")
		if strings.IndexByte(l, '\b') >= 0 {
			var out []rune
			for _, r := range l {
				if r == '\b' {
					if len(out) > 0 {
						out = out[:len(out)-1]
					}
					continue
				}
				out = append(out, r)
			}
			l = string(out)
		}
		lines[i] = l
	}
	s = strings.Join(lines, "\n")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
	return strings.ToValidUTF8(s, "�")
}
