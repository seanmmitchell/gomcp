package tools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type jobOutputIn struct {
	patternOptions
	ID       int    `json:"id" jsonschema:"job id from the launch result or job_list"`
	Title    string `json:"title,omitempty" jsonschema:"include the job's short title so people can identify this fetch while it runs. Use the launch title or summarize the known purpose. Omit commands and secrets"`
	Offset   *int64 `json:"offset,omitempty" jsonschema:"byte offset to read from (default: continue after the last read; 0 rereads everything)"`
	Wait     int    `json:"wait,omitempty" jsonschema:"seconds to wait for new output, a wait_for match or the job's end (default 0, max 300)"`
	WaitFor  string `json:"wait_for,omitempty" jsonschema:"regular expression: stop waiting once the new output matches it, e.g. a prompt such as 'msf6.*> $'"`
	Screen   bool   `json:"screen,omitempty" jsonschema:"return the visible terminal screen instead of the output stream (tmux jobs; for full-screen programs like top or vim)"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"most bytes of output to return (default: the server limit)"`
}

type jobInputIn struct {
	patternOptions
	ID      int      `json:"id" jsonschema:"job id"`
	Input   string   `json:"input,omitempty" jsonschema:"text to type into the job"`
	NoEnter bool     `json:"no_enter,omitempty" jsonschema:"do not press Enter after input. With only keys, Enter is not pressed"`
	Keys    []string `json:"keys,omitempty" jsonschema:"keys to press after the input, as tmux names: C-c, C-d, C-z, Escape, Tab, Up, Down, F1, ..."`
	Wait    int      `json:"wait,omitempty" jsonschema:"seconds to wait for the reply (default 2, max 300)"`
	WaitFor string   `json:"wait_for,omitempty" jsonschema:"regular expression: return as soon as the new output matches it"`
}

type jobKillIn struct {
	ID     int    `json:"id" jsonschema:"job id"`
	Signal string `json:"signal,omitempty" jsonschema:"INT, TERM (default), KILL, HUP, QUIT, USR1 or USR2; sent to the job's whole process group"`
	Remove bool   `json:"remove,omitempty" jsonschema:"also delete the finished job's session and output"`
}

type jobListIn struct {
	State string `json:"state,omitempty" jsonschema:"case-insensitive substring of the short state, such as running, exited or unknown; gone matches missing tmux sessions"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum number of matching jobs, newest first (0: all)"`
}

func (r *registry) addJobs() {
	add(r, &mcp.Tool{
		Name:  "job_output",
		Title: "Read a background job's output",
		Description: "Read new output from a background job started or handed off by bash or a native tool, with its " +
			"state and exit code once it ends. Include its title alongside the id on each read. Each call continues where the last one stopped; offset rereads. " +
			"wait and wait_for block until output arrives, a pattern such as a prompt appears, or the job " +
			"ends. screen returns the visible terminal of a tmux job.",
	}, false, r.jobOutput)

	add(r, &mcp.Tool{
		Name:  "job_input",
		Title: "Type into a background job",
		Description: "Send input to a running background job, as typed at its terminal: a line of text " +
			"(Enter is pressed after it unless no_enter) and/or keys such as C-c (sent without Enter). Drives REPLs, msfconsole, ssh, " +
			"database shells and prompts. Returns the job's reply, waiting up to wait seconds or until " +
			"wait_for matches.",
	}, true, r.jobInput)

	add(r, &mcp.Tool{
		Name:  "job_kill",
		Title: "Stop a background job",
		Description: "Send a signal (TERM by default) to a background job's whole process group and report " +
			"whether it ended. remove also deletes a finished job's session and output. To interrupt a " +
			"program gently use job_input with keys [\"C-c\"].",
	}, true, r.jobKill)

	add(r, &mcp.Tool{
		Name:  "job_list",
		Title: "List background jobs",
		Description: "List background jobs across sessions and connections with id, title when supplied, state, exit code, age, " +
			"time limit, working directory and command, plus the tmux command a person can use to watch each one. " +
			"Filter by a case-insensitive state substring and set limit to show the newest matches first.",
	}, false, r.jobList)
}

func (r *registry) job(id int) (jobMeta, error) {
	if id <= 0 {
		return jobMeta{}, fmt.Errorf("id is required (job_list shows the jobs)")
	}
	return r.jobs.load(id)
}

func (r *registry) waitDuration(sec, def int) time.Duration {
	if sec <= 0 {
		sec = def
	}
	return time.Duration(min(sec, 300)) * time.Second
}

func compileOptional(expr, name string) (*regexp.Regexp, error) {
	if expr == "" {
		return nil, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("bad %s pattern: %w", name, err)
	}
	return re, nil
}

func (r *registry) jobOutput(ctx context.Context, in jobOutputIn) (string, error) {
	j, err := r.job(in.ID)
	if err != nil {
		return "", err
	}
	// A poll can describe an untitled job for this call. The launch title
	// stays authoritative across readers.
	if j.Title == "" {
		j.Title = cleanJobTitle(in.Title)
	}
	until, err := compileOptional(in.expression(in.WaitFor, false), "wait_for")
	if err != nil {
		return "", err
	}
	maxBytes := r.cfg.MaxOutput
	if in.MaxBytes > 0 {
		maxBytes = min(in.MaxBytes, r.cfg.MaxOutput)
	}
	wait := time.Duration(0)
	if in.Wait > 0 || until != nil {
		wait = r.waitDuration(in.Wait, 30)
	}
	return r.jobs.output(ctx, j, outputOpts{Offset: in.Offset, Wait: wait, Until: until, Screen: in.Screen, Max: maxBytes, ReplyLimit: r.cfg.MaxOutput})
}

func (r *registry) jobInput(ctx context.Context, in jobInputIn) (string, error) {
	j, err := r.job(in.ID)
	if err != nil {
		return "", err
	}
	if in.Input == "" && len(in.Keys) == 0 && in.NoEnter {
		return "", fmt.Errorf("nothing to send: give input or keys")
	}
	until, err := compileOptional(in.expression(in.WaitFor, false), "wait_for")
	if err != nil {
		return "", err
	}
	// The reply starts at the output's current end, so it stands alone. The
	// read mark moves only with the reply: an input that is refused (the job
	// has ended, a bad key name) leaves earlier output unread.
	var from int64
	if st, err := os.Stat(r.jobs.path(j.ID, ".log")); err == nil {
		from = st.Size()
	}
	// Enter follows typed input, or is the whole input when nothing else is
	// given. With keys alone it is not pressed: keys: ["C-c"] must not
	// first press Enter and so answer a pending prompt.
	enter := !in.NoEnter && (in.Input != "" || len(in.Keys) == 0)
	if err := r.jobs.input(ctx, j, in.Input, enter, in.Keys); err != nil {
		return "", err
	}
	return r.jobs.output(ctx, j, outputOpts{Offset: &from, Wait: r.waitDuration(in.Wait, 2), Until: until, Max: r.cfg.MaxOutput, ReplyLimit: r.cfg.MaxOutput})
}

func (r *registry) jobKill(ctx context.Context, in jobKillIn) (string, error) {
	j, err := r.job(in.ID)
	if err != nil {
		return "", err
	}
	return r.jobs.kill(ctx, j, in.Signal, in.Remove)
}

func (r *registry) jobList(ctx context.Context, in jobListIn) (string, error) {
	if in.Limit < 0 {
		return "", errors.New("limit must be nonnegative")
	}
	r.jobs.expire(ctx) // so no job past its limit is listed as running
	all := r.jobs.list()
	if in.Limit > 0 {
		slices.Reverse(all)
	}
	want := strings.ToLower(strings.TrimSpace(in.State))
	type row struct {
		job   jobMeta
		state jobState
	}
	var jobs []row
	sessions, tmuxJobs, titles := r.cfg.stateful(), false, false
	for _, j := range all {
		st := r.jobs.state(ctx, j)
		if want != "" && !st.matchesListFilter(want) {
			continue
		}
		jobs = append(jobs, row{j, st})
		sessions = sessions || j.AgentSession != ""
		tmuxJobs = tmuxJobs || j.Backend == "tmux"
		titles = titles || j.Title != ""
		if len(jobs) == in.Limit {
			break
		}
	}
	if len(jobs) == 0 {
		if want != "" || in.Limit > 0 {
			return "no background jobs match", nil
		}
		return "no background jobs (start one with bash and background: true)", nil
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	header := "ID\tSTATE\tAGE\tLIMIT"
	if sessions {
		header += "\tSESSION"
	}
	if tmuxJobs {
		header += "\tATTACH"
	}
	if titles {
		header += "\tTITLE"
	}
	fmt.Fprintln(tw, header+"\tCWD\tCOMMAND")
	canAttach := tmuxJobs && have("tmux")
	owners := make(map[string]map[string]string)
	attached := false
	for _, item := range jobs {
		j, st := item.job, item.state
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s", j.ID, st.Text, duration(time.Since(j.Started)), limitText(j, st))
		if sessions {
			fmt.Fprintf(tw, "\t%s", orDash(j.AgentSession))
		}
		if tmuxJobs {
			hint := ""
			if canAttach && j.Backend == "tmux" && !st.Unknown {
				hint = r.jobs.verifiedAttachHint(ctx, j, st, owners)
				attached = attached || hint != ""
			}
			fmt.Fprintf(tw, "\t%s", orDash(hint))
		}
		if titles {
			fmt.Fprintf(tw, "\t%s", orDash(j.Title))
		}
		fmt.Fprintf(tw, "\t%s\t%s\n", escape(j.Cwd, false), clipLine(escape(j.Command, false), 100))
	}
	tw.Flush()
	if attached {
		fmt.Fprintf(&b, "[attach as %s]", currentUser())
	} else if !tmuxJobs && !r.jobs.tmux {
		b.WriteString("[no tmux: jobs are plain processes; install tmux for attachable, interactive jobs]")
	}
	table := strings.TrimRight(b.String(), "\n")
	if limit := r.cfg.MaxOutput; limit > 0 && len(table) > limit {
		// A clipped table can contain only the column names and footer.
		// Keep the newest job IDs intact for a reconnecting reader.
		b.Reset()
		if in.Limit == 0 {
			slices.Reverse(jobs)
		}
		for _, item := range jobs {
			id := fmt.Sprintf("job %d", item.job.ID)
			row := id + " " + item.state.short()
			if b.Len()+len(row) > limit {
				if b.Len()+len(id) > limit {
					break
				}
				row = id
			}
			b.WriteString(row + "\n")
		}
		return strings.TrimSpace(b.String()), nil
	}
	return table, nil
}

func (st jobState) matchesListFilter(want string) bool {
	// A missing tmux session is "gone" in the table and "ended" in compact output.
	return strings.Contains(st.short(), want) ||
		(strings.HasPrefix(st.Text, "gone ") && strings.Contains("gone", want))
}

// The job list has already verified the pane of a running job. An exit file
// alone says nothing about the retained terminal: after a tmux restart a
// different job can use the same session name. Check session ownership once
// per recorded socket for all such rows.
func (m *jobManager) verifiedAttachHint(ctx context.Context, j jobMeta, st jobState, owners map[string]map[string]string) string {
	if st.Running && st.PID > 0 && st.PID == j.PID {
		return m.attachHint(j)
	}
	if j.TmuxSocket == "" || ctx.Err() != nil {
		return ""
	}
	sessions, checked := owners[j.TmuxSocket]
	if !checked {
		sessions = make(map[string]string)
		out, err := m.tmuxCmd(ctx, j, "list-sessions", "-F", "#{session_name} #{"+tmuxOwner+"}")
		if err == nil {
			for line := range strings.SplitSeq(out, "\n") {
				if name, mark, ok := strings.Cut(line, " "); ok {
					sessions[name] = mark
				}
			}
		}
		owners[j.TmuxSocket] = sessions
	}
	if sessions[j.Session] == m.ownerMark(j.ID) {
		return m.attachHint(j)
	}
	return ""
}

// limitText is a job's time limit for job_list: what is left while it
// runs.
func limitText(j jobMeta, st jobState) string {
	switch {
	case j.Deadline == nil:
		return "none"
	case !st.Running && !st.Unknown:
		return FormatDuration(j.limit())
	}
	if left := time.Until(*j.Deadline); left > 0 {
		return duration(left) + " left"
	}
	return "due"
}

// jobLimitText tells the model how long background jobs may run.
func jobLimitText(cfg Config) string {
	def, max := cfg.JobTimeout, cfg.JobMaxTimeout
	switch {
	case def < 0:
		return "An immediate job runs until it ends or is stopped. Use timeout to give it a time limit."
	case max > 0:
		return fmt.Sprintf("An immediate job is stopped after %s, or after timeout seconds (at most %s).", FormatDuration(def), FormatDuration(max))
	}
	return fmt.Sprintf("An immediate job is stopped after %s, or after timeout seconds. Use timeout -1 for no limit.", FormatDuration(def))
}

// jobLimit is the time limit of a job started with timeout sec (0: the
// default, negative: none), or 0 for no limit. note says why the server
// gave it a shorter one.
func (r *registry) jobLimit(sec int) (limit time.Duration, note string) {
	limit = max(r.cfg.JobTimeout, 0)
	switch {
	case sec < 0:
		limit = 0
	case sec > 0:
		// Capped before multiplying, so a huge value cannot overflow.
		limit = time.Duration(min(int64(sec), int64(math.MaxInt64/time.Second))) * time.Second
	}
	if c := r.cfg.JobMaxTimeout; c > 0 && (limit == 0 || limit > c) {
		return c, "this server allows at most " + FormatDuration(c)
	}
	return limit, ""
}

// waitForRestore keeps the call's private snapshot available until the job
// has restored it. A close after acknowledgement cannot invalidate the job.
func (m *jobManager) waitForRestore(ctx context.Context, j jobMeta, dir string) error {
	ready := m.path(j.ID, ".ready")
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	var nextStateCheck time.Time
	var failure error
	for {
		if marker, err := os.Stat(ready); err == nil {
			if j.Deadline != nil && (marker.ModTime().After(*j.Deadline) ||
				j.finishPipeStartup != nil && !time.Now().Before(*j.Deadline)) {
				return fmt.Errorf("session startup exceeded the job deadline: %w", context.DeadlineExceeded)
			}
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		// A close, exit or cancellation may race with the shell writing
		// the marker. Check for its acknowledgement once more on failure.
		if failure != nil {
			return failure
		}
		// Explicit close removes the snapshot, even while a login profile
		// is blocked. An unlimited job could otherwise hold the call forever.
		if _, err := os.Stat(dir); err != nil {
			failure = fmt.Errorf("accessing the session startup snapshot: %w", err)
			continue
		}
		// Checking a tmux job can start a process. Poll the marker more
		// often so a slow login profile does not spawn 20 clients a second.
		if now := time.Now(); !now.Before(nextStateCheck) {
			nextStateCheck = now.Add(time.Second)
			state := m.state(ctx, j)
			if !state.Running && !state.Unknown {
				failure = fmt.Errorf("ended before restoring its session (%s)", state.Text)
				continue
			}
		}

		select {
		case <-ctx.Done():
			failure = fmt.Errorf("waiting for the shell to restore its session: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// finishStartup owns the job's private restore script after launch. A failed
// handoff must stop the job before dropping a snapshot it may still need.
func (m *jobManager) finishStartup(ctx context.Context, j jobMeta, dir string, err error) error {
	if err == nil {
		if j.Deadline != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, *j.Deadline)
			defer cancel()
		}
		err = m.waitForRestore(ctx, j, dir)
	}
	if j.finishPipeStartup != nil {
		var ready string
		if err == nil {
			ready = m.path(j.ID, ".ready")
		}
		if stopErr := j.finishPipeStartup(ready); stopErr != nil {
			return fmt.Errorf("background job %d: %w (could not finish startup cleanup, snapshot retained)", j.ID, errors.Join(err, stopErr))
		}
	}
	if err == nil {
		// The job already consumed the snapshot. A later session sweep
		// can retry cleanup without reporting a failed launch to the caller.
		_ = os.RemoveAll(dir)
		return nil
	}
	if j.ID != 0 && j.finishPipeStartup == nil {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, killErr := m.kill(stop, j, "KILL", false)
		if state := m.state(stop, j); state.Running || state.Unknown {
			return fmt.Errorf("background job %d: %w (snapshot retained, job status: %s)", j.ID, errors.Join(err, killErr), state.Text)
		}
	}
	if j.ID != 0 {
		err = fmt.Errorf("background job %d: %w (job_output shows its status and output)", j.ID, err)
	}
	return errors.Join(err, os.RemoveAll(dir))
}

// startBackground is bash with background set.
func (r *registry) startBackground(ctx context.Context, in bashIn) (string, error) {
	limit, note := r.jobLimit(in.Timeout)
	var before string // where the job started, if not where the session is
	dir := expandPath(in.Cwd)
	launch := jobLaunch{title: in.Title}
	if m, ok := sessionFrom(ctx); ok {
		// In the session's directory, with its variables; the job does not
		// change the session.
		dir, before = r.sessionStartDir(m, in.Cwd)
		if abs, aerr := filepath.Abs(dir); aerr == nil {
			dir = abs // the job and the session's shell get the same directory
		}
		launch.session = m.ID
		if posixShell(r.cfg.Shell) {
			startup, err := r.sessions.shellCall(m.ID, startupPrefix)
			if err != nil {
				return "", err
			}
			launch.snapshot = startup
			launch.argv = func(ready string) []string { return r.sessionArgv(m, in.Command, dir, startup, ready) }
		} else {
			launch.vars = sessionVars(m)
		}
	}
	j, err := r.jobs.startIn(ctx, in.Command, dir, limit, launch)
	if err != nil {
		return "", err
	}
	first, err := r.jobs.output(ctx, j, outputOpts{Wait: time.Second, Max: r.cfg.MaxOutput / 4})
	if err != nil {
		first = "(could not read output: " + err.Error() + ")"
	}
	msg := fmt.Sprintf("started background %s (%s backend). Use job_output to read it, job_input to type into it and job_kill to stop it.", j.label(), j.Backend)
	if hint := r.jobs.attachHint(j); hint != "" {
		msg += fmt.Sprintf(" A person can watch it with: %s (as %s)", hint, currentUser())
	}
	if j.Deadline != nil {
		msg += fmt.Sprintf(" It is stopped after %s, at %s", FormatDuration(limit), j.Deadline.Format(time.RFC3339))
		if note != "" {
			msg += " (" + note + ")"
		}
		msg += "."
	} else {
		msg += " It has no time limit: stop it with job_kill once it is no longer needed."
	}
	return before + msg + "\n" + first, nil
}
