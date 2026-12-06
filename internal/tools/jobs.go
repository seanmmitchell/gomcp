package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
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
//	next       the next job id

// jobMeta is a job's <id>.json.
type jobMeta struct {
	ID      int    `json:"id"`
	Command string `json:"command"`
	Cwd     string `json:"cwd"`
	Backend string `json:"backend"` // tmux or pipe
	Session string `json:"session,omitempty"`
	PID     int    `json:"pid"` // process group leader
	// StartID identifies the pipe job's process beyond its PID (its start
	// time), so a reused PID is not taken for the job. Empty if unknown.
	StartID string    `json:"start_id,omitempty"`
	Started time.Time `json:"started"`
}

// tmuxPane and tmuxSession are exact tmux targets for a job's session.
// A bare name would fall back to a prefix match: once gomcp-1 is gone,
// "-t gomcp-1" would reach gomcp-10.
func tmuxPane(session string) string    { return "=" + session + ":" }
func tmuxSession(session string) string { return "=" + session }

// tmuxNoSession reports whether a failed tmux command failed because the
// session (or the whole tmux server) does not exist, as opposed to a
// timeout, a cancelled request or a broken tmux.
func tmuxNoSession(err error) bool {
	msg := err.Error()
	// "is not installed": without tmux its sessions are unreachable too.
	for _, s := range []string{"can't find session", "no server running", "error connecting to", "server exited unexpectedly", "is not installed"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

type jobManager struct {
	dir    string
	socket string // tmux -L name
	tmux   bool
	shell  []string
	keep   int // finished jobs to keep

	mu    sync.Mutex
	pipes map[int]*pipeJob // pipe jobs started by this process
}

type pipeJob struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func newJobManager(dir, socket, backend string, shell []string) *jobManager {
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
	return fmt.Sprintf("tmux -L %s attach -t %s", m.socket, j.Session)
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

// start launches command in the background.
func (m *jobManager) start(ctx context.Context, command, cwd string) (jobMeta, error) {
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return jobMeta{}, fmt.Errorf("cwd %s is not a directory", cwd)
	}
	id, err := m.allocate()
	if err != nil {
		return jobMeta{}, fmt.Errorf("allocating a job: %w", err)
	}
	j := jobMeta{ID: id, Command: command, Cwd: cwd, Started: time.Now().UTC()}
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
// anything; the wrapper then records the exit code.
func (m *jobManager) startTmux(ctx context.Context, j *jobMeta) error {
	j.Backend, j.Session = "tmux", fmt.Sprintf("gomcp-%d", j.ID)
	channel := fmt.Sprintf("gomcp-go-%d", j.ID)
	script := `tmux wait-for "$1"; exitf="$2"; shift 2; "$@"; echo $? > "$exitf"`
	args := []string{
		"-f", os.DevNull, "start-server", ";",
		"set-option", "-g", "remain-on-exit", "on", ";",
		"set-option", "-g", "history-limit", "100000", ";",
		"new-session", "-d", "-s", j.Session, "-x", "200", "-y", "50", "-c", j.Cwd,
		"sh", "-c", script, "sh", channel, m.path(j.ID, ".exit"),
	}
	args = append(append(args, m.shell...), j.Command)
	// On any failure, end the session (if tmux created it before failing):
	// the job is not recorded, so nothing may be left running.
	// context.WithoutCancel: this must happen even if the request was
	// cancelled. The target is exact, so it cannot reach another job.
	abandon := func() {
		_, _ = m.tmuxCmd(context.WithoutCancel(ctx), "kill-session", "-t", tmuxSession(j.Session))
	}
	if _, err := m.tmuxCmd(ctx, args...); err != nil {
		abandon()
		return fmt.Errorf("starting tmux session: %w", err)
	}
	logCmd := "cat >> " + shellQuote(m.path(j.ID, ".log"))
	if _, err := m.tmuxCmd(ctx, "pipe-pane", "-o", "-t", tmuxPane(j.Session), logCmd); err != nil {
		abandon()
		return fmt.Errorf("recording output: %w", err)
	}
	if _, err := m.tmuxCmd(ctx, "wait-for", "-S", channel); err != nil {
		abandon()
		return fmt.Errorf("releasing the job: %w", err)
	}
	pid, err := m.tmuxCmd(ctx, "display-message", "-p", "-t", tmuxPane(j.Session), "#{pane_pid}")
	if err == nil {
		j.PID, _ = strconv.Atoi(strings.TrimSpace(pid))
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
	// job is neither signalled nor removed.
	Unknown bool
	Exit    *int   // set when the exit code is known
	PID     int    // the process group to signal while Running
	Text    string // e.g. "running", "exited 0", "killed"
}

func (m *jobManager) state(ctx context.Context, j jobMeta) jobState {
	if b, err := os.ReadFile(m.path(j.ID, ".exit")); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return jobState{Exit: &code, Text: fmt.Sprintf("exited %d", code)}
		}
	}
	switch j.Backend {
	case "tmux":
		gone := jobState{Text: "gone (its tmux session no longer exists)"}
		out, err := m.tmuxCmd(ctx, "display-message", "-p", "-t", tmuxPane(j.Session), "#{session_name}\t#{pane_dead}\t#{pane_pid}")
		if err != nil {
			if ctx.Err() == nil && tmuxNoSession(err) {
				return gone
			}
			return jobState{Unknown: true, Text: fmt.Sprintf("unknown (asking tmux failed: %v)", err)}
		}
		// For a missing target display-message may succeed with empty
		// fields, so the session name must match.
		f := strings.Split(strings.TrimSpace(out), "\t")
		if len(f) != 3 || f[0] != j.Session {
			return gone
		}
		if f[1] == "1" {
			return jobState{Text: "ended (killed by a signal)"}
		}
		pid, _ := strconv.Atoi(f[2])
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
		scr, err := m.tmuxCmd(ctx, "capture-pane", "-p", "-J", "-t", tmuxPane(j.Session))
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

// readFrom reads path from offset to its end, keeping at most the last
// limit bytes. It returns the data, the file size and how many bytes it
// skipped.
func readFrom(path string, offset, limit int64) ([]byte, int64, int64, error) {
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
	if st := m.state(ctx, j); !st.Running {
		return fmt.Errorf("job %d is not running (%s)", j.ID, st.Text)
	}
	if j.Backend == "tmux" {
		if text != "" {
			if _, err := m.tmuxCmd(ctx, "send-keys", "-t", tmuxPane(j.Session), "-l", "--", text); err != nil {
				return err
			}
		}
		if enter {
			if _, err := m.tmuxCmd(ctx, "send-keys", "-t", tmuxPane(j.Session), "Enter"); err != nil {
				return err
			}
		}
		if len(keys) > 0 {
			if _, err := m.tmuxCmd(ctx, append([]string{"send-keys", "-t", tmuxPane(j.Session)}, keys...)...); err != nil {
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
		if _, err := io.WriteString(p.stdin, text); err != nil {
			return fmt.Errorf("writing to the job: %w", err)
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
			if _, err := io.WriteString(p.stdin, "\n"); err != nil {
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
	if j.Backend == "tmux" {
		_, _ = m.tmuxCmd(ctx, "kill-session", "-t", tmuxSession(j.Session))
	}
	m.removeFiles(j.ID)
}

func (m *jobManager) removeFiles(id int) {
	for _, ext := range []string{".log", ".exit", ".read", ".json"} {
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
