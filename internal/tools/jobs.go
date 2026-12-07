package tools

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"syscall"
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
//	<id>.exit  exit code  <id>.read the read mark: the end of the output
//	                                the last read returned
//	<id>.expired  the time limit, once the job was stopped for passing it
//	<id>.<start>.launch  immutable durable startup decision (published metadata or aborted reservation)
//	<id>.<start>.launch.read  durable output cursor (older records may use <id>.read)
//	<id>.<start>.launch.pending  source for publication, revocable before removing an aborted job
//	next       the next job id

// launchOwner identifies the gomcp process still preparing a durable job.
type launchOwner struct {
	PID     int    `json:"pid"`
	StartID string `json:"start_id,omitempty"`
}

func (o *launchOwner) alive() bool {
	if !processAlive(o.PID) {
		return false
	}
	start, exited := processIdentity(o.PID)
	return !exited && (o.StartID == "" || start == "" || start == o.StartID)
}

// jobMeta describes an ordinary job or one stage of a durable launch.
type jobMeta struct {
	ID           int          `json:"id"`
	Command      string       `json:"command"`
	Cwd          string       `json:"cwd"`
	Backend      string       `json:"backend"`                 // tmux or pipe
	Durable      bool         `json:"durable,omitempty"`       // uses the independent tmux server in the data directory
	PIDNamespace string       `json:"pid_namespace,omitempty"` // verified Linux worker namespace
	OwnerMark    string       `json:"owner_mark,omitempty"`    // durable tmux ownership token chosen at allocation
	Launcher     *launchOwner `json:"launcher,omitempty"`      // set only in the initial durable reservation
	Session      string       `json:"session,omitempty"`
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
	// EndMark is what a tmux job's wrapper prints after the command ends
	// (see startTmux): once it is in the log, so is all the command's
	// output. Empty for pipe jobs and in jobs started by older versions.
	EndMark string `json:"end_mark,omitempty"`
	aborted bool   // the immutable decision contains the reservation
	guarded bool   // this reservation uses a revocable publication file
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
// "C#Projects" would become "C0rojects", and strftime then rewrites "%"
// sequences ("100%data" loses "%d"). Every "#" and "%" in cmd must be
// inside single quotes (shellQuote); each is produced by printf instead,
// which works on every tmux version, unlike doubling it.
func noHash(cmd string) string {
	if !strings.ContainsAny(cmd, "#%") {
		return cmd
	}
	return `h=$(printf '\043'); p=$(printf '\045'); ` +
		strings.NewReplacer("#", `'"$h"'`, "%", `'"$p"'`).Replace(cmd)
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
	for _, s := range []string{"can't find session", "can't find pane", "no server running", "server exited unexpectedly"} {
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

	marks sync.Mutex // serialises reading and moving the read marks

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
	if j.Backend != "tmux" || j.Durable {
		return ""
	}
	// Quoted: zsh (the default shell on Kali and macOS) expands a word
	// that starts with = to a command's path.
	return fmt.Sprintf("tmux -L %s attach -t '%s'", m.socket, tmuxSession(j.Session))
}

// allocate reserves the next job id by creating its metadata file.
func (m *jobManager) allocate(j *jobMeta) (int, error) {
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
		var err error
		if j.Durable {
			j.ID, j.Backend, j.Session = id, "tmux", fmt.Sprintf("gomcp-%d-%d", id, j.Started.UnixNano())
			j.OwnerMark = m.ownerMark(id)
			// Older servers still reserve this ID, but their metadata reader
			// sees no top-level ID and skips it during listing and pruning.
			err = publishNew(m.path(id, ".json"), durableReservation{j})
		} else {
			var f *os.File
			f, err = os.OpenFile(m.path(id, ".json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				_ = f.Close()
			}
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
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

// publishNew installs a complete record only if this process wins the name.
// Durable launches use Unix hard links so an observer never sees partial JSON,
// and a competing commit or abort cannot replace the winner.
func publishNew(path string, record any) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	return publishFile(f, path, record)
}

// Close the complete file before linking it into place without replacement.
func publishFile(f *os.File, path string, record any) error {
	err := json.NewEncoder(f).Encode(record)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func (m *jobManager) save(j jobMeta) error {
	b, _ := json.MarshalIndent(j, "", "  ")
	return writeAtomic(m.path(j.ID, ".json"), b)
}

type durableReservation struct {
	Job *jobMeta `json:"durable_job,omitempty"`
}

// readJobRecord also accepts the flat records from earlier servers.
func readJobRecord(path string) (jobMeta, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return jobMeta{}, err
	}
	var record struct {
		jobMeta
		durableReservation
	}
	if err := json.Unmarshal(b, &record); err != nil {
		return jobMeta{}, err
	}
	if record.Job != nil {
		record.Job.guarded = true
		return *record.Job, nil
	}
	return record.jobMeta, nil
}

var errNoJob = errors.New("no job")

func (m *jobManager) reservation(id int) (jobMeta, error) {
	j, err := readJobRecord(m.path(id, ".json"))
	if errors.Is(err, os.ErrNotExist) {
		return j, fmt.Errorf("%w %d (job_list shows the jobs)", errNoJob, id)
	}
	if err != nil || j.ID != id {
		return j, fmt.Errorf("job %d: unreadable metadata", id)
	}
	return j, nil
}

func (m *jobManager) load(id int) (jobMeta, error) {
	j, err := m.reservation(id)
	if err != nil {
		return j, err
	}
	if j.Launcher != nil {
		decision, err := readJobRecord(m.launchPath(j))
		if err == nil {
			if decision.ID != id || !decision.Durable || !decision.Started.Equal(j.Started) {
				return j, fmt.Errorf("job %d: unreadable launch decision", id)
			}
			decision.aborted = decision.Launcher != nil
			return decision, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return j, err
		}
	}
	return j, nil
}

// Scope the decision to this launch even if an ID is later reused.
func (m *jobManager) launchPath(j jobMeta) string {
	return m.path(j.ID, fmt.Sprintf(".%d.launch", j.Started.UnixNano()))
}

func (m *jobManager) workerSocket() string {
	return filepath.Join(filepath.Dir(m.dir), "durable.sock")
}

func (m *jobManager) tmuxCmd(ctx context.Context, j jobMeta, args ...string) (string, error) {
	socket := []string{"-L", m.socket}
	if j.Durable {
		// -N prevents a missing worker from being started inside the MCP service.
		socket = []string{"-N", "-S", m.workerSocket()}
	}
	return output(ctx, runOpts{Timeout: 10 * time.Second}, "tmux", append(socket, args...)...)
}

// start launches command in the background. A positive limit is the time
// it may run before expire stops it; 0 is no limit.
func (m *jobManager) start(ctx context.Context, command, cwd string, limit time.Duration) (jobMeta, error) {
	return m.launch(ctx, jobMeta{Command: command, Cwd: cwd}, append(append([]string{}, m.shell...), command), limit)
}

// startDurable runs a named executable on the external tmux server. Passing
// its absolute path as argv keeps both the task name and directory out of shell syntax.
func (m *jobManager) startDurable(ctx context.Context, dir, name string, limit time.Duration) (jobMeta, error) {
	if dir == "" {
		return jobMeta{}, errors.New("durable jobs are disabled (configure --durable-jobs-dir)")
	}
	if !durableName.MatchString(name) {
		return jobMeta{}, errors.New("command must be one durable job name (letters, digits, underscores and hyphens)")
	}
	if runtime.GOOS == "windows" || !have("tmux") {
		return jobMeta{}, errors.New("durable jobs require tmux on Unix")
	}
	path := filepath.Join(expandPath(dir), name)
	fi, err := os.Lstat(path)
	if err != nil {
		return jobMeta{}, fmt.Errorf("durable job %q: %w", name, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return jobMeta{}, fmt.Errorf("durable job %q must be a regular executable file", name)
	}
	ns, err := workerPIDNamespace(ctx, m.workerSocket())
	if err != nil {
		return jobMeta{}, fmt.Errorf("checking the independent tmux worker at %s: %w", m.workerSocket(), err)
	}
	return m.launch(ctx, jobMeta{Command: name, Cwd: home(), Durable: true, PIDNamespace: ns}, []string{path}, limit)
}

var durableName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func (m *jobManager) launch(ctx context.Context, j jobMeta, argv []string, limit time.Duration) (jobMeta, error) {
	cwd := j.Cwd
	// Absolute, so a tmux job (which changes to it from its pane's own
	// start directory) and a pipe job resolve it the same way.
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return jobMeta{}, fmt.Errorf("cwd %s is not a directory", cwd)
	}
	j.Cwd, j.Started = cwd, time.Now().UTC()
	if j.Durable {
		pid := os.Getpid()
		start, _ := processStartID(pid)
		j.Launcher = &launchOwner{PID: pid, StartID: start}
	}
	if limit > 0 {
		d := j.Started.Add(limit)
		j.Deadline = &d
	}
	id, err := m.allocate(&j)
	if err != nil {
		return jobMeta{}, fmt.Errorf("allocating a job: %w", err)
	}
	j.ID = id
	if m.tmux || j.Durable {
		err = m.startTmux(ctx, &j, argv)
	} else {
		err = m.startPipe(&j)
	}
	if err != nil {
		if j.Durable {
			decision := m.launchPath(j)
			// Transport cancellation can reach the call before the shutdown
			// signal does. Keep the outcome for either lost submission.
			if ctx.Err() != nil {
				linkErr := os.Link(m.path(id, ".json"), decision)
				if linkErr != nil && !errors.Is(linkErr, os.ErrExist) && !errors.Is(linkErr, os.ErrNotExist) {
					return jobMeta{}, errors.Join(err, fmt.Errorf("recording interrupted startup: %w", linkErr))
				}
			}
			if _, statErr := os.Stat(decision); !errors.Is(statErr, os.ErrNotExist) {
				// The final outcome remains visible until the job is removed.
				return jobMeta{}, err
			}
		}
		if cleanupErr := m.removeFiles(j); cleanupErr != nil {
			return jobMeta{}, errors.Join(err, fmt.Errorf("cleaning up job %d: %w", j.ID, cleanupErr))
		}
		return jobMeta{}, err
	}
	if !j.Durable {
		if err := m.save(j); err != nil {
			return j, err
		}
	}
	m.prune(ctx)
	return j, nil
}

// startTmux runs the command in a new session. The pane first waits on a
// tmux channel, so pipe-pane is recording before the command prints
// anything; the wrapper then changes to the job's directory (in the shell,
// not with new-session -c, which tmux expands as a format: "#" in a path
// would change it), runs the command and records its exit code. The log
// and the exit file are written under umask 077, so they are 0600 whatever
// the tmux server's umask; the command itself keeps that umask.
//
// The wrapper leads the job's process group, so job_kill's signals and C-c
// reach it too. It handles them with ":" (not "", which the command would
// inherit as ignored) and so outlives them. Were it to die, tmux would
// close the pane and hang up a job that shuts down gracefully or goes on (a
// reload), and the exit code would be lost. That keeps a job going only if
// the signal is handled by the job's shell itself (a trap in the command)
// or by a program that shell execs in its place. bash execs a lone simple
// command that has no redirections ("server", not "server 2>&1" or
// "server > log"), and from 5.1 on also the last of a list if it has none;
// other shells, such as dash, may fork even a lone one. Otherwise the
// shell dies of TERM, HUP, QUIT, USR1 or USR2: the wrapper then exits, and
// as session leader its exit hangs up the program. HUP is left alone: when
// the terminal hangs up (tmux kill-session) only the wrapper, as session
// leader, gets HUP, and its death passes HUP on to the job. job_kill sends
// HUP past the wrapper instead (see signal). The wrapper also keeps the
// terminal open for a job that redirects all its input and output.
//
// Once the command has ended, the wrapper prints the job's EndMark and
// waits (up to about 5s) for it to reach the log before it records the
// exit code and ends. When the pane's process exits, tmux closes the
// terminal as soon as it has nothing left to read, and on Linux output
// the kernel has not yet handed over does not count: the command's last
// lines would be lost. The mark is an OSC sequence that tmux ignores (it
// does not start with a digit) and cleanTerminal removes.
func (m *jobManager) startTmux(ctx context.Context, j *jobMeta, argv []string) error {
	if !j.Durable {
		j.Backend, j.Session = "tmux", fmt.Sprintf("gomcp-%d", j.ID)
	}
	j.EndMark = "gomcp-end-" + rand.Text()
	channel := fmt.Sprintf("gomcp-go-%d", j.ID)
	gate := `tmux wait-for "$1"; `
	var pending *os.File
	if j.Durable {
		// Both commit (in Go) and abort (in the pane) link to the same name.
		// A late publisher cannot report success after the startup gate timed out.
		// Check the winning record even when the launcher just died after commit.
		channel = m.launchPath(*j)
		// Open the publication source before the worker can abort. Removing
		// the job unlinks this name first, so a resumed launcher cannot
		// publish after both the reservation and the decision are gone.
		var err error
		pending, err = os.OpenFile(channel+".pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer os.Remove(pending.Name())
		defer pending.Close()
		gate = `decision=$1; intent=${1%.*.launch}.json; n=0; ` +
			`while [ ! -f "$decision" ]; do n=$((n+1)); ` +
			`if [ "$n" -ge 600 ] || ! kill -0 ` + strconv.Itoa(j.Launcher.PID) + ` 2>/dev/null; then ` +
			`[ -f "$intent" ] || break; ln "$intent" "$decision" 2>/dev/null; fi; sleep 0.1; done; ` +
			`if ! grep -qF -- "$4" "$decision" 2>/dev/null; then tmux kill-pane -t "$TMUX_PANE"; exit 1; fi; exec </dev/null; `
	}
	script := gate + `exitf=$2 logf=$3 endm=$4; ` +
		`if cd -- "$5"; then shift 5; trap : INT TERM QUIT USR1 USR2; "$@"; rc=$?; else rc=1; fi; ` +
		`printf '\033]%s\007' "$endm"; n=0; ` +
		`until tail -c 65536 "$logf" 2>/dev/null | grep -qF -- "$endm" || [ "$n" -ge 100 ]; do sleep 0.05; n=$((n+1)); done; ` +
		`umask 077; echo "$rc" > "$exitf"`
	args := []string{
		"-f", os.DevNull, "start-server", ";",
		"set-option", "-g", "remain-on-exit", "on", ";",
		"set-option", "-g", "history-limit", "100000", ";",
		"new-session", "-d", "-s", j.Session, "-x", "200", "-y", "50",
	}
	if j.Durable {
		// The independent worker supplies the task environment. Do not
		// import update-environment variables from the submitting client.
		args = append(args, "-E")
	}
	cmd := []string{"sh", "-c", script, "sh", channel, m.path(j.ID, ".exit"), m.path(j.ID, ".log"), j.EndMark, j.Cwd}
	cmd = append(cmd, argv...)
	for _, a := range cmd {
		args = append(args, tmuxArg(a))
	}
	// Marked as this job's in the same command list, so the mark is there
	// whenever the session is. tmux skips the rest of the list when
	// new-session fails, so a session of the same name that belongs to
	// another gomcp ("duplicate session") is not marked.
	args = append(args, ";", "set-option", "-t", tmuxPane(j.Session), tmuxOwner, m.expectedOwner(*j))
	// Once the session exists, end it on any later failure: the job is not
	// recorded, so nothing may be left running. That includes a timeout or a
	// cancelled request, after which the server may still have created it.
	// Only a session marked as this job's is ended. context.WithoutCancel:
	// this must happen even if the request was cancelled.
	abandon := func() {
		actx := context.WithoutCancel(ctx)
		if m.ownSession(actx, *j) {
			_, _ = m.tmuxCmd(actx, *j, "kill-session", "-t", tmuxSession(j.Session))
		}
	}
	for attempt := 1; ; attempt++ {
		_, err := m.tmuxCmd(ctx, *j, args...)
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
		if j.Durable {
			return fmt.Errorf("starting durable job (check the independent tmux worker at %s): %w", m.workerSocket(), err)
		}
		return fmt.Errorf("starting tmux session: %w", err)
	}
	// The job's own pane, before anyone can add another to the session.
	// Fields are separated by spaces: without a UTF-8 locale tmux prints a
	// tab (as any control or non-ASCII byte) as "_".
	ids, err := m.tmuxCmd(ctx, *j, "display-message", "-p", "-t", tmuxPane(j.Session), "#{pane_id} #{pane_pid}")
	if err == nil {
		fields := strings.Fields(ids)
		if len(fields) == 2 && strings.HasPrefix(fields[0], "%") {
			j.Pane = fields[0]
			j.PID, err = strconv.Atoi(fields[1])
		}
		if err != nil || j.PID <= 0 {
			err = fmt.Errorf("unexpected reply %q", ids)
		}
	}
	if err != nil {
		abandon()
		return fmt.Errorf("finding the job's pane: %w", err)
	}
	logCmd := noHash("umask 077; cat >> " + shellQuote(m.path(j.ID, ".log")))
	if _, err := m.tmuxCmd(ctx, *j, "pipe-pane", "-o", "-t", j.Pane, logCmd); err != nil {
		abandon()
		return fmt.Errorf("recording output: %w", err)
	}
	if j.Durable {
		if err := ctx.Err(); err != nil {
			abandon()
			return err
		}
		j.Launcher = nil
		if err := publishFile(pending, channel, *j); err != nil {
			abandon()
			if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist) {
				return errors.New("durable job startup was interrupted before publication")
			}
			return fmt.Errorf("publishing durable job: %w", err)
		}
		return nil
	}
	if _, err := m.tmuxCmd(ctx, *j, "wait-for", "-S", channel); err != nil {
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
	Removed bool   // a previously observed durable job has been removed
	Exit    *int   // set when the exit code is known
	PID     int    // the process group to signal while Running
	Text    string // e.g. "running", "exited 0", "killed"
}

// state is the job's status, saying so when the job was stopped at its
// time limit.
func (m *jobManager) state(ctx context.Context, j jobMeta) jobState {
	st := m.endState(ctx, j)
	if !st.Running && !st.Unknown && !st.Removed {
		if b, err := os.ReadFile(m.path(j.ID, ".expired")); err == nil {
			st.Text += "; stopped at its time limit of " + strings.TrimSpace(string(b))
		}
	}
	// Reading the exit file, tmux query and time-limit annotation may span
	// removal and reuse of the numeric ID. Validate after all those reads.
	if err := m.checkGeneration(j); err != nil {
		if errors.Is(err, errJobRemoved) {
			return jobState{Removed: true, Text: "removed"}
		}
		return jobState{Unknown: true, Text: "unknown (" + err.Error() + ")"}
	}
	return st
}

var errJobRemoved = errors.New("job was removed")

func (m *jobManager) checkGeneration(j jobMeta) error {
	if !j.Durable {
		return nil
	}
	current, err := m.reservation(j.ID)
	if errors.Is(err, errNoJob) {
		return errJobRemoved
	}
	if err != nil {
		return err
	}
	if current.Started.IsZero() {
		return fmt.Errorf("job %d: unreadable start time", j.ID)
	}
	if !current.Durable || !current.Started.Equal(j.Started) {
		return errJobRemoved
	}
	return nil
}

// endState is the job's status from its exit file, or else from tmux or
// the process table.
func (m *jobManager) endState(ctx context.Context, j jobMeta) jobState {
	if owner := j.Launcher; owner != nil {
		// A long-running call may span publication, removal, or ID reuse.
		// Observe the owner before loading the decision: a dead launcher
		// cannot subsequently commit, but a live one can commit and exit.
		var nsErr error
		active := false
		if !j.aborted {
			nsErr = m.checkJobNamespace(ctx, j)
			active = nsErr == nil && owner.alive()
		}
		current, err := m.load(j.ID)
		if errors.Is(err, errNoJob) {
			return jobState{Removed: true, Text: "removed"}
		}
		if err != nil {
			return jobState{Unknown: true, Text: "unknown (" + err.Error() + ")"}
		}
		if !current.Durable || !current.Started.Equal(j.Started) {
			return jobState{Removed: true, Text: "removed"}
		}
		if current.Launcher != nil {
			if !current.aborted && nsErr != nil {
				return jobState{Unknown: true, Text: "unknown (" + nsErr.Error() + ")"}
			}
			if !current.aborted && active {
				return jobState{Unknown: true, Text: "starting (waiting for durable job publication)"}
			}
			return jobState{Text: "interrupted during startup (task did not run)"}
		}
		j = current
	}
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

// signalName turns tmux's name for the signal that killed a pane's process
// into SIGKILL and the like: tmux gives a number on Linux, a lower-case name
// on the BSDs and macOS, and nothing before tmux 3.3.
func signalName(s string) string {
	n, err := strconv.Atoi(s)
	switch {
	case s == "":
		return "a signal"
	case err != nil:
		return "SIG" + strings.TrimPrefix(strings.ToUpper(s), "SIG")
	}
	// Only numbers that are the same on every Unix and CPU: USR1, say, is
	// 10 on most Linux systems, 16 on MIPS and 30 on macOS.
	names := map[int]string{1: "HUP", 2: "INT", 3: "QUIT", 6: "ABRT", 9: "KILL", 13: "PIPE", 14: "ALRM", 15: "TERM"}
	if name, ok := names[n]; ok {
		return "SIG" + name
	}
	return "signal " + s
}

// liveState asks tmux or the process table about a job that has not
// recorded an exit code.
func (m *jobManager) liveState(ctx context.Context, j jobMeta) jobState {
	switch j.Backend {
	case "tmux":
		p, err := m.pane(ctx, j)
		switch {
		case err != nil:
			if ctx.Err() == nil && (tmuxNoSession(err) || (!j.Durable && errors.Is(err, errNotInstalled))) {
				return jobState{Text: "gone (its tmux session no longer exists)"}
			}
			return jobState{Unknown: true, Text: fmt.Sprintf("unknown (asking tmux failed: %v)", err)}
		case !p.owned && ctx.Err() != nil:
			// tmux may have been stopped before it answered.
			return jobState{Unknown: true, Text: fmt.Sprintf("unknown (asking tmux failed: %v)", ctx.Err())}
		case !p.owned:
			return jobState{Text: "gone (its tmux session no longer exists)"}
		case p.dead:
			// The wrapper ended without recording an exit code: it was
			// killed (by KILL, say).
			return jobState{Text: "ended (killed by " + signalName(p.signal) + ")"}
		}
		// The PID returned here is also used by job_kill and deadline
		// enforcement. Only expose it in the worker's PID namespace.
		if err := m.checkJobNamespace(ctx, j); err != nil {
			return jobState{Unknown: true, Text: "unknown (" + err.Error() + ")"}
		}
		return jobState{Running: true, PID: p.pid, Text: "running"}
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

// paneInfo is what tmux says about a job's pane.
type paneInfo struct {
	owned, dead bool
	pid         int
	signal      string // the signal that killed a dead pane's process, if tmux says
}

// pane asks tmux about a tmux job's own pane. owned is false when the pane
// is gone or is no longer the job's: pane ids restart with the tmux server,
// and a later server (shared by another gomcp, say) may give the same id,
// or even the same session name, to another job. For a missing target
// display-message may also succeed with empty fields. Jobs recorded before
// pane ids were kept are matched by session name alone.
func (m *jobManager) pane(ctx context.Context, j jobMeta) (paneInfo, error) {
	// Space-separated, as in startTmux: no field holds a space (a session
	// name that did would not be the job's anyway). The signal has a
	// prefix, as tmux leaves it (and formats it does not know) empty.
	out, err := m.tmuxCmd(ctx, j, "display-message", "-p", "-t", j.paneTarget(), "#{session_name} #{pane_dead} #{pane_pid} g#{pane_dead_signal}")
	if err != nil {
		return paneInfo{}, err
	}
	f := strings.Fields(out)
	if len(f) != 4 || f[0] != j.Session {
		return paneInfo{}, nil
	}
	p := paneInfo{dead: f[1] == "1", signal: strings.TrimPrefix(f[3], "g")}
	p.pid, _ = strconv.Atoi(f[2])
	if j.Pane != "" {
		if p.pid != j.PID {
			return paneInfo{}, nil
		}
	} else {
		// Recorded before pane ids were kept: matched by name, unless the
		// session is marked as another job's. A mark tmux gave no answer
		// for (a timeout or a cancelled request) may be another job's.
		mark, err := m.sessionMark(ctx, j)
		switch {
		case err != nil && (ctx.Err() != nil || errors.Is(err, errTimedOut)):
			return paneInfo{}, err
		case err == nil && mark != m.expectedOwner(j):
			return paneInfo{}, nil
		}
	}
	p.owned = true
	return p, nil
}

// sessionMark returns the tmuxOwner mark of the job's session. It fails
// when tmux gives no answer, when there is no such session, and when the
// session is unmarked (one started by an older gomcp).
func (m *jobManager) sessionMark(ctx context.Context, j jobMeta) (string, error) {
	out, err := m.tmuxCmd(ctx, j, "show-options", "-v", "-t", tmuxPane(j.Session), tmuxOwner)
	return strings.TrimRight(out, "\r\n"), err
}

// The durable launch token survives reopening the data directory through
// another path to the same files. Older records used the path-based mark.
func (m *jobManager) expectedOwner(j jobMeta) string {
	if j.OwnerMark != "" {
		return j.OwnerMark
	}
	return m.ownerMark(j.ID)
}

// ownSession reports whether the job's session exists and is marked as
// this job's.
func (m *jobManager) ownSession(ctx context.Context, j jobMeta) bool {
	mark, err := m.sessionMark(ctx, j)
	return err == nil && mark == m.expectedOwner(j)
}

// ownPane checks that the job's pane still exists and is the job's.
func (m *jobManager) ownPane(ctx context.Context, j jobMeta) error {
	p, err := m.pane(ctx, j)
	if err != nil {
		return err
	}
	if !p.owned {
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
		if j.Launcher != nil {
			return "", errors.New("no durable job screen before startup completes")
		}
		if j.Backend != "tmux" {
			return "", errors.New("screen needs a tmux job")
		}
		if err := m.ownPane(ctx, j); err != nil {
			return "", err
		}
		scr, err := m.tmuxCmd(ctx, j, "capture-pane", "-p", "-J", "-t", j.paneTarget())
		if err != nil {
			return "", err
		}
		st := m.state(ctx, j)
		if st.Removed {
			return "", errJobRemoved
		}
		return fmt.Sprintf("[job %d: %s; visible screen]\n%s", j.ID, st.Text, strings.TrimRight(scr, "\n")), nil
	}

	logPath := m.path(j.ID, ".log")
	m.marks.Lock()
	mark, err := m.readMark(j)
	m.marks.Unlock()
	start := mark
	switch {
	case o.Offset != nil:
		// The read mark is needed only to continue after the last read: an
		// unreadable one is unknown here, and replaced below.
		start = max(*o.Offset, 0)
		if err != nil {
			mark = -1
		}
	case errors.Is(err, errBadMark):
		return "", fmt.Errorf("%w: give offset to read from there (0 for all its output), which also resets the mark", err)
	case err != nil:
		return "", fmt.Errorf("%w (give offset to read anyway)", err)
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
		if st.Removed {
			return "", errJobRemoved
		}
		if !st.Running && j.Backend == "tmux" {
			m.settleLog(ctx, j)
		}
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
	// A cancelled call's reply is never delivered: leave the read mark, so
	// the next call returns this output.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := m.advanceMark(j, mark, size); err != nil {
		return "", err
	}

	text := cleanTerminal(data)
	header := fmt.Sprintf("[job %d: %s; output bytes %d-%d", j.ID, st.Text, start, size)
	if skipped > 0 {
		header += fmt.Sprintf(", first %d new bytes skipped", skipped)
	}
	if upto := min(start, size); mark >= 0 && upto > mark {
		// An offset past output no call has returned (job_input's reply
		// starts after the input): the mark moves past it, so say so.
		header += fmt.Sprintf("; %d unread bytes before %d not shown (offset %d shows them)", upto-mark, upto, mark)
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

// errBadMark is readMark's error for a read mark file that holds no byte
// offset: an older gomcp, which wrote it in place, died or ran out of disk
// space between emptying and writing it.
var errBadMark = errors.New("holds no byte offset")

// A durable reader that outlives its job may only write its own generation.
func (m *jobManager) markPath(j jobMeta) string {
	if j.Durable {
		return m.launchPath(j) + ".read"
	}
	return m.path(j.ID, ".read")
}

// readMark returns the job's read mark, or 0 if it has none yet. A mark
// that cannot be read is an error, never 0, which would return the whole
// log again. The caller holds m.marks.
func (m *jobManager) readMark(j jobMeta) (int64, error) {
	for try := 1; ; try++ {
		b, err := os.ReadFile(m.markPath(j))
		if errors.Is(err, os.ErrNotExist) && j.Durable && j.OwnerMark == "" {
			// Resume from the old numeric cursor until this job's first
			// generation-specific cursor is written.
			b, err = os.ReadFile(m.path(j.ID, ".read"))
		}
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err == nil {
			n, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			if perr == nil && n >= 0 {
				return n, nil
			}
			err = errBadMark
		}
		// Try again first: on Windows the read fails while another gomcp
		// process replaces the file, and an older gomcp empties it before
		// it writes it.
		switch {
		case try < 5:
		case err == errBadMark:
			return 0, fmt.Errorf("job %d's read mark %w", j.ID, err)
		default:
			return 0, fmt.Errorf("reading job %d's read mark: %w", j.ID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// advanceMark moves the job's read mark from mark, where this call's read
// started, to size, where the output it returns ends. If another call has
// moved the mark meanwhile, it is left alone: that call may have been
// abandoned before its reply was delivered, or this one may be, and output
// is better shown twice than never. A mark that holds no offset is
// replaced, so reads without an offset work again.
func (m *jobManager) advanceMark(j jobMeta, mark, size int64) error {
	m.marks.Lock()
	defer m.marks.Unlock()
	cur, err := m.readMark(j)
	// Validate after reading the log and cursor, before delivering either
	// another job's bytes or an acknowledgement of consuming them.
	if generationErr := m.checkGeneration(j); generationErr != nil {
		return generationErr
	}
	if !errors.Is(err, errBadMark) && (err != nil || cur != mark || size <= cur) {
		return nil
	}
	if !j.Durable {
		if _, err := os.Stat(m.path(j.ID, ".json")); err != nil {
			return nil
		}
	}
	path := m.markPath(j)
	_ = writeAtomic(path, []byte(strconv.FormatInt(size, 10)))
	if j.Durable && errors.Is(m.checkGeneration(j), errJobRemoved) {
		_ = removeIfPresent(path)
		return errJobRemoved
	}
	return nil
}

// writeAtomic replaces path with data through a temporary file and a
// rename, so a reader in this or another gomcp process sees the old
// content or the new, never a torn file.
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// On Windows the rename fails while another process has the file
		// open: try again for a moment.
		for try := 1; ; try++ {
			if err = os.Rename(f.Name(), path); err == nil || try == 5 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// settleLog waits until a finished tmux job's last output is in its log.
// That output travels from the pane through the tmux server to the
// pipe-pane process that appends it to the log. Once the job's EndMark is
// in the log, it has arrived. Without the mark there (the wrapper was
// killed or gave up waiting for it, or the job is from an older version,
// whose wrapper wrote the exit file as soon as the command exited), the
// log is taken as complete once both files have been quiet for a moment.
// A job that ended a while ago costs nothing.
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
		if j.EndMark != "" {
			if tail, _, _, err := readFrom(m.path(j.ID, ".log"), 0, 64<<10); err == nil && bytes.Contains(tail, []byte(j.EndMark)) {
				return
			}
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
	return readOpen(f, offset, limit)
}

// readOpen is readFrom on the open file f.
func readOpen(f *os.File, offset, limit int64) ([]byte, int64, int64, error) {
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
	if j.Durable {
		return errors.New("durable batch jobs do not accept input")
	}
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
			if _, err := m.tmuxCmd(ctx, j, "send-keys", "-t", j.paneTarget(), "-l", "--", tmuxArg(text)); err != nil {
				return err
			}
		}
		if enter {
			if _, err := m.tmuxCmd(ctx, j, "send-keys", "-t", j.paneTarget(), "Enter"); err != nil {
				return err
			}
		}
		if len(keys) > 0 {
			args := []string{"send-keys", "-t", j.paneTarget()}
			for _, k := range keys {
				args = append(args, tmuxArg(k)) // the key ";"
			}
			if _, err := m.tmuxCmd(ctx, j, args...); err != nil {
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
	if st.Removed {
		return fmt.Sprintf("job %d was already removed", j.ID), nil
	}
	if st.Unknown {
		// Never signal a process that may not be the job. A pipe job's
		// record can still be removed: that deletes only its files and
		// touches no process. A tmux job is left alone until tmux answers.
		msg := fmt.Sprintf("job %d is in an %s state: not signalled", j.ID, st.Text)
		if !remove || j.Backend == "tmux" {
			return "", errors.New(msg + " or removed")
		}
		if err := m.removeFiles(j); err != nil {
			return "", fmt.Errorf("%s; removing its files: %w", msg, err)
		}
		return msg + "; removed its record and output (its process, if any, was not touched)", nil
	}
	msg := ""
	if st.Running {
		sent, err := m.signal(ctx, j, st.PID, sig)
		if err != nil {
			return "", fmt.Errorf("signalling job %d: %w", j.ID, err)
		}
		// USR1 and USR2 usually ask a program to report or reload, not to
		// end: look once, after a moment. Other signals usually end it.
		ends := sig != "USR1" && sig != "USR2"
		switch {
		case !sent:
			st = m.state(ctx, j)
		case ends:
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				if st = m.state(ctx, j); !st.Running || !time.Now().Before(deadline) {
					break
				}
			}
		default:
			time.Sleep(200 * time.Millisecond)
			st = m.state(ctx, j)
		}
		if sent {
			msg = fmt.Sprintf("sent SIG%s to job %d; now %s", sig, j.ID, st.Text)
		} else {
			msg = fmt.Sprintf("job %d has no process besides its wrapper shell to send SIG%s to (its command may run in a process group of its own); now %s", j.ID, sig, st.Text)
		}
		if st.Running && sent && ends {
			msg += " (try signal KILL)"
		}
	} else {
		msg = fmt.Sprintf("job %d is not running (%s)", j.ID, st.Text)
	}
	if remove {
		if st.Running || st.Unknown {
			return msg, errors.New(msg + "; not removed while it may still run")
		}
		if err := m.removeJob(ctx, j); err != nil {
			return "", fmt.Errorf("%s; removing job: %w", msg, err)
		}
		msg += "; removed its session and output"
	}
	return msg, nil
}

// signal sends sig to the job's process group, led by pid. A tmux job's
// group is led by its wrapper (see startTmux), which must not get HUP from
// job_kill: the job may handle HUP (a reload) and go on, but the wrapper
// would die, and the job would be taken for ended and lose its terminal.
// HUP goes to the rest of the group instead; sent is false if the group
// held nothing else. As startTmux says, this keeps a job going only when
// its shell handles HUP or execs the program that does.
func (m *jobManager) signal(ctx context.Context, j jobMeta, pid int, sig string) (sent bool, err error) {
	if j.Backend != "tmux" || sig != "HUP" {
		return true, signalGroup(pid, sig)
	}
	pids, err := groupMembers(ctx, pid)
	if err != nil {
		return false, fmt.Errorf("listing the job's processes: %w", err)
	}
	for _, p := range pids {
		if p == pid {
			continue
		}
		if proc, err := os.FindProcess(p); err == nil {
			_ = proc.Signal(syscall.SIGHUP) // it may have ended meanwhile
			_ = proc.Release()
		}
		sent = true
	}
	return sent, nil
}

// groupMembers lists the processes in process group pgid (Unix).
func groupMembers(ctx context.Context, pgid int) ([]int, error) {
	want := strconv.Itoa(pgid)
	var pids []int
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
			if err != nil {
				continue // ended meanwhile
			}
			// The command name in parentheses may hold spaces; the fields
			// after it are the state, the parent and the process group.
			s := string(b)
			if f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:]); len(f) > 2 && f[2] == want {
				pids = append(pids, pid)
			}
		}
		return pids, nil
	}
	out, err := output(ctx, runOpts{Timeout: 10 * time.Second, Max: 8 << 20}, "ps", "-A", "-o", "pid=", "-o", "pgid=")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == want {
			if pid, err := strconv.Atoi(f[0]); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	return pids, nil
}

func (m *jobManager) removeJob(ctx context.Context, j jobMeta) error {
	// Only the job's own session is ended: one of the same name may belong
	// to another gomcp on the same tmux socket. Its mark says so even when
	// the job's pane was closed and a pane a person added remains; a job
	// from before sessions were marked is matched by its pane.
	if j.Backend == "tmux" {
		var owned bool
		if j.Durable {
			// Durable sessions are marked at creation. Query the exact
			// session even if the job's pane has already been closed.
			out, err := m.tmuxCmd(ctx, j, "display-message", "-p", "-t", tmuxPane(j.Session), "#{session_name} #{"+tmuxOwner+"}")
			if err != nil && !tmuxNoSession(err) {
				return fmt.Errorf("checking durable session %s: %w", j.Session, err)
			}
			session, mark, _ := strings.Cut(strings.TrimRight(out, "\r\n"), " ")
			if err == nil && session == j.Session {
				owned = mark == m.expectedOwner(j)
				if !owned && j.OwnerMark == "" {
					// An older server may have computed its mark from a different
					// path to this directory. Verify its recorded pane and PID.
					if j.Pane != "" {
						pane, err := m.pane(ctx, j)
						if err != nil {
							return err
						}
						owned = pane.owned
					}
					if !owned {
						return fmt.Errorf("cannot verify the owner of durable session %s; retry using its original data directory path", j.Session)
					}
				}
			}
		} else {
			owned = m.ownSession(ctx, j) || m.ownPane(ctx, j) == nil
		}
		if owned {
			if _, err := m.tmuxCmd(ctx, j, "kill-session", "-t", tmuxSession(j.Session)); err != nil && !tmuxNoSession(err) {
				return err
			}
		}
	}
	return m.removeFiles(j)
}

// Another server may already have removed an artifact during cleanup.
func removeIfPresent(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *jobManager) removeFiles(j jobMeta) error {
	id := j.ID
	// Not while advanceMark writes the read mark, which it would leave behind.
	m.marks.Lock()
	defer m.marks.Unlock()
	if j.Durable {
		current, err := readJobRecord(m.path(id, ".json"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.ID != id || !current.Durable || !current.Started.Equal(j.Started) {
			return fmt.Errorf("job ID %d now belongs to another job", id)
		}
		for _, path := range []string{m.launchPath(j) + ".pending", m.markPath(j)} {
			if err := removeIfPresent(path); err != nil {
				return err
			}
		}
	}
	for _, ext := range []string{".log", ".exit", ".read", ".expired"} {
		if err := removeIfPresent(m.path(id, ext)); err != nil {
			return err
		}
	}
	// Leave the reservation discoverable for a retry if any cleanup fails.
	entries, err := os.ReadDir(m.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		for _, suffix := range []string{".read.*.tmp", ".json.*.tmp", ".*.launch.*.tmp"} {
			if match, _ := filepath.Match(strconv.Itoa(id)+suffix, e.Name()); match {
				if err := removeIfPresent(filepath.Join(m.dir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	// Keep the decision for as long as its reservation is visible. If
	// removal is interrupted, a committed job must never look unstarted.
	if err := removeIfPresent(m.path(id, ".json")); err != nil {
		return err
	}
	if j.Durable {
		return m.clearOrphanDecision(m.launchPath(j))
	}
	return nil
}

// A decision is installed after the reservation. Read them in that order so
// a concurrent launch cannot be mistaken for an interrupted removal.
func (m *jobManager) clearOrphanDecision(path string) error {
	decision, err := readJobRecord(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !decision.Durable || m.launchPath(decision) != path {
		return nil
	}
	current, err := readJobRecord(m.path(decision.ID, ".json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && current.Started.Equal(decision.Started) {
		return nil
	}
	// Earlier launchers did not use a revocable source file. Keep their
	// abort in place until they can no longer try to publish.
	if !decision.guarded && decision.Launcher != nil {
		if m.checkJobNamespace(context.Background(), decision) != nil || decision.Launcher.alive() {
			return nil
		}
	}
	return removeIfPresent(path)
}

// A reader may die during a final cursor write while a peer removes its job.
var durableCursorFile = regexp.MustCompile(`^([1-9][0-9]*)\.(-?[0-9]+)\.launch\.read(?:\.[0-9]+\.tmp)?$`)

func (m *jobManager) reapOrphanDecisions() {
	entries, _ := os.ReadDir(m.dir)
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(m.dir, e.Name())
		if strings.HasSuffix(e.Name(), ".launch") {
			m.clearOrphanDecision(path)
		} else if match := durableCursorFile.FindStringSubmatch(e.Name()); match != nil {
			id, idErr := strconv.Atoi(match[1])
			stamp, stampErr := strconv.ParseInt(match[2], 10, 64)
			j := jobMeta{ID: id, Started: time.Unix(0, stamp), Durable: true}
			if idErr == nil && stampErr == nil && errors.Is(m.checkGeneration(j), errJobRemoved) {
				_ = removeIfPresent(path)
			}
		}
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
		m.reapOrphanDecisions()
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
// running after m.grace. A job an earlier check sent SIGTERM to m.grace or
// more ago gets SIGKILL at once: that check may have ended before it could
// send it (its gomcp exited, or the job_list call that ran it ended), and
// a tmux job's wrapper outlives SIGTERM, so a job that ignores it would run
// on. A job whose state is unknown is left for a later check: it is never
// signalled (see jobState).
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
		st := m.state(ctx, j)
		if !st.Running || st.Unknown {
			continue
		}
		// Marked first, so whoever sees the job end learns why. The marker
		// is written once: its time is when the job first got SIGTERM.
		marker := m.path(j.ID, ".expired")
		sig, marked := "TERM", false
		if fi, err := os.Stat(marker); err == nil {
			if now.Sub(fi.ModTime()) >= m.grace {
				sig = "KILL"
			}
		} else if err := os.WriteFile(marker, []byte(FormatDuration(j.limit())+"\n"), 0o600); err != nil {
			continue
		} else {
			marked = true
		}
		if err := signalGroup(st.PID, sig); err != nil {
			if marked {
				_ = os.Remove(marker)
			}
			continue
		}
		stopped = append(stopped, j)
		groups[j.ID] = st.PID
	}
	// The group is checked as well as the job: a program that ignores TERM
	// can outlive the job's shell, and a tmux pane then reads as ended.
	alive := func(j jobMeta) bool {
		if st := m.state(ctx, j); st.Running && !st.Unknown {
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
