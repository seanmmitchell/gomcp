package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/seanmmitchell/gomcp/internal/privfs"
)

// sessionFree are the tools that need no session in stateful mode: the one
// that opens it, the one that finds it again, and the initial health check. They take the session
// argument too, so an agent that passes it to every tool is not refused,
// but do nothing with it (session_list names the session to show with id).
var sessionFree = []string{"session_start", "session_list", "guest_health"}

// sessionArgText describes the session argument of the tools that need it.
const sessionArgText = "required: your session id from session_start, like s1a2b3c4d5e6f (session_list shows the open sessions)"

// inputSchema is In's input schema. In stateful mode it adds the session
// argument, and, where relative paths follow the session (follow: on a
// server with bash, see dir), with the descriptions of paths relative to
// the home directory saying they are relative to the session's directory.
//
// session is required except for the free tools (sessionFree), which
// accept it so an agent that passes it everywhere is not refused. Models
// fill in required arguments far more reliably than ones a description
// asks for. The SDK refuses a call without it before add sees it, as any
// call that does not match its schema, so that refusal names session_start
// only through the argument's description. The receiving middleware records
// that rejection. A malformed, unknown or closed session reaches add.
func inputSchema[In any](stateful, free, follow bool) (*jsonschema.Schema, error) {
	s, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[whitespaceMode](): {Types: []string{"string", "boolean"}, Enum: []any{"auto", true, false}, Default: json.RawMessage(`"auto"`)},
	}})
	if err != nil || !stateful {
		return s, err
	}
	if s.Properties == nil {
		s.Properties = map[string]*jsonschema.Schema{}
	}
	if _, own := s.Properties["session"]; own {
		return nil, errors.New("the input has its own session argument")
	}
	for name, p := range s.Properties {
		if follow {
			p.Description = strings.ReplaceAll(p.Description, "the home directory", "the session's working directory")
		}
		if name == "cwd" {
			p.Description += "; for this call only: the session stays where it is"
		}
	}
	desc := sessionArgText
	if free {
		desc = "optional: your session id, if you have one (this tool does not need it)"
	} else {
		s.Required = append([]string{"session"}, s.Required...)
	}
	s.Properties["session"] = &jsonschema.Schema{Type: "string", Description: desc}
	s.PropertyOrder = append([]string{"session"}, s.PropertyOrder...)
	return s, nil
}

// sessionArg is the session argument of a call ("" without one).
func sessionArg(req *mcp.CallToolRequest) string {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return ""
	}
	var a struct {
		Session string `json:"session"`
	}
	_ = json.Unmarshal(req.Params.Arguments, &a)
	return a.Session
}

type (
	sessionKey    struct{}
	newSessionKey struct{}
)

// newSession is what add passes session_start: the id it reserved, so the
// call's audit record carries it, and the client.
type newSession struct{ id, client string }

// useSession checks that the call's session is open, marks it used, and
// returns ctx carrying it for the tool (see sessionFrom).
func (r *registry) useSession(ctx context.Context, id string) (context.Context, error) {
	if id == "" {
		return ctx, errors.New("session is required: this server keeps sessions. Call session_start with a topic " +
			"and pass the id it returns as session to every other tool (session_list shows the open sessions)")
	}
	// Validate before constructing the lock path, including for unknown IDs.
	if !validSessionID(id) {
		_, err := r.sessions.load(id)
		return ctx, err
	}
	lock := r.sessions.activity(id)
	if _, err := lock.TryRLockContext(ctx, 20*time.Millisecond); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, loadErr := r.sessions.load(id); loadErr != nil {
				return ctx, loadErr
			}
		}
		return ctx, err
	}
	m, err := r.sessions.use(id, r.auditDetails())
	if err != nil {
		_ = lock.Unlock()
		return ctx, err
	}
	release := sync.OnceFunc(func() {
		r.sessions.touch(id)
		_ = lock.Unlock()
	})
	return context.WithValue(ctx, sessionKey{}, sessionUse{m, release}), nil
}

type sessionUse struct {
	meta    sessionMeta
	release func()
}

func sessionFrom(ctx context.Context) (sessionMeta, bool) {
	use, ok := ctx.Value(sessionKey{}).(sessionUse)
	return use.meta, ok
}

// dir is the directory relative paths of a call resolve against: its
// session's working directory, or its workspace if that is gone. "" (the
// home directory) outside a session, and on a server without bash, where
// sessions only group calls (the directory comes from bash commands, which
// such a server does not show; see sessionDetail).
func (r *registry) dir(ctx context.Context) string {
	m, ok := sessionFrom(ctx)
	switch {
	case !ok || !r.enabled("bash", true):
		return ""
	case isDir(m.Cwd):
		return m.Cwd
	case workspaceOK(m):
		return m.Workspace
	}
	return ""
}

// workspaceOK reports whether the session's workspace is still its own: a
// private directory of this user, not a symlink, which another user could
// not have swapped.
func workspaceOK(m sessionMeta) bool {
	return m.Workspace != "" && privfs.CheckDir(m.Workspace) == nil
}

func isDir(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// clientName is the name and version the client gave in its initialize
// request, as the audit log keeps it.
func clientName(req *mcp.CallToolRequest) string {
	if req == nil || req.Session == nil {
		return ""
	}
	if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil {
		return clipLine(strings.TrimSpace(p.ClientInfo.Name+" "+p.ClientInfo.Version), 256)
	}
	return ""
}

type sessionStartIn struct {
	Topic string `json:"topic" jsonschema:"what this session is for, in a few words (session_list shows it, so you can find the session again)"`
}

type sessionListIn struct {
	ID  string `json:"id,omitempty" jsonschema:"optional: a session id, to show that session in detail (its directories, the names of the variables it keeps and its background jobs) instead of the list"`
	All bool   `json:"all,omitempty" jsonschema:"list every session, closed ones too (default: the 20 most recently used open ones)"`
}

type sessionCloseIn struct{}

// sessionListMax is how many open sessions session_list shows unless all.
const sessionListMax = 20

func (r *registry) addSessions() {
	bash := r.enabled("bash", true)
	start := "Start a session and get its id. Call it before anything else, and pass the id as session to every " +
		"other tool"
	var does []string
	if r.cfg.Audit != nil {
		does = append(does, "it groups your calls in the audit log")
	}
	if bash && posixShell(r.cfg.Shell) {
		does = append(does, "cd and export/unset in its bash calls carry over to its later calls")
	}
	if len(does) > 0 {
		start += ": " + strings.Join(does, ", and ")
	}
	if bash && posixShell(r.cfg.Shell) {
		start += ". The session gets its own workspace directory, where its first bash call starts and relative paths resolve"
	} else if bash {
		start += ". The session gets its own workspace directory, where its bash calls start and relative paths resolve"
	}
	start += ". Start one per task or topic (and one per parallel line of work or subagent)"
	if r.enabled("session_close", true) {
		start += "; close it with session_close when the task is done."
	} else {
		start += "; sessions close on their own after a while unused."
	}
	add(r, &mcp.Tool{
		Name:        "session_start",
		Title:       "Start a session",
		Description: start,
	}, false, r.sessionStart)

	list := "List the open sessions, most recently used first, with id, age, last use, client, working directory " +
		"and topic, from this and earlier connections. Use it to find your session again. id shows one session in detail."
	if !r.auditDetails() {
		list = "List the open sessions, most recently used first, with id, age, last use, client and topic, from this " +
			"and earlier connections. Use it to find your session again. id shows one session in detail. This server " +
			"does not run bash, so it does not show the sessions' directories or variables."
	}
	add(r, &mcp.Tool{
		Name:        "session_list",
		Title:       "List sessions",
		Description: list,
	}, false, r.sessionList)

	add(r, &mcp.Tool{
		Name:  "session_close",
		Title: "Close a session",
		Description: "Close your session (the session argument) when its task is done: later calls with its id fail, " +
			"and the variables it kept are deleted. Its workspace is kept unless it is empty, and its background " +
			"jobs keep running (job_kill stops them). Sessions unused for a while are closed on their own.",
	}, true, r.sessionClose)
}

func (r *registry) sessionStart(ctx context.Context, in sessionStartIn) (string, error) {
	ns, _ := ctx.Value(newSessionKey{}).(newSession)
	topic := strings.TrimSpace(strings.Join(strings.Fields(in.Topic), " "))
	if topic == "" {
		r.sessions.discard(ns.id)
		return "", errors.New("topic is required: say in a few words what this session is for")
	}
	if ns.id == "" {
		return "", errors.New("no session id was reserved for this call") // add reserves it
	}
	bash := r.enabled("bash", true)
	m, err := r.sessions.create(ns.id, clipLine(topic, 200), ns.client, bash)
	if err != nil {
		r.sessions.discard(ns.id)
		return "", err
	}
	msg := fmt.Sprintf("session %s started; pass session: %q to every other tool.\n", m.ID, m.ID)
	if !bash {
		return msg + "This server has no shell: the session groups your calls.", nil
	}
	msg += "workspace: " + m.Workspace + " (bash starts there; relative paths resolve there)\n"
	msg += "Jobs and host services are shared across sessions.\n"
	if !posixShell(r.cfg.Shell) {
		return msg + fmt.Sprintf("The shell here (%s) is not a POSIX shell: each bash call starts in the session's "+
			"directory, but a change of directory or environment does not carry over to the next call: do the steps "+
			"that need it in one call, or pass cwd.", strings.Join(r.cfg.Shell, " ")), nil
	}
	return msg + "cd and export/unset (source venv/bin/activate too) carry over to later calls in this session; " +
		"shell variables that are not exported, functions, aliases, options, traps and umask do not. A bash result " +
		"says when the session's directory changed. $GOMCP_SESSION and $GOMCP_WORKSPACE hold the id and the " +
		"workspace. A new session starts afresh.", nil
}

func (r *registry) sessionList(ctx context.Context, in sessionListIn) (string, error) {
	if in.ID != "" {
		return r.sessionDetail(ctx, in.ID)
	}
	details := r.auditDetails()
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	if details {
		fmt.Fprintln(tw, "ID\tSTATE\tSTARTED\tLAST USED\tCLIENT\tCWD\tTOPIC")
	} else {
		fmt.Fprintln(tw, "ID\tSTATE\tSTARTED\tLAST USED\tCLIENT\tTOPIC")
	}
	n, closed, more := 0, 0, 0
	for _, m := range r.sessions.list() {
		state := "open"
		if m.Closed != nil {
			closed++
			if !in.All {
				continue
			}
			state = "closed"
			if m.Expired {
				state = "expired"
			}
		}
		if !in.All && n == sessionListMax {
			more++
			continue
		}
		n++
		row := []string{m.ID, state, duration(time.Since(m.Created)) + " ago", duration(time.Since(m.LastUsed)) + " ago",
			orDash(escape(m.Client, false))}
		if details {
			row = append(row, orDash(escape(m.Cwd, false)))
		}
		row = append(row, orDash(escape(m.Topic, false)))
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	tw.Flush()
	if n == 0 {
		msg := "no open sessions (session_start starts one)"
		if closed > 0 && !in.All {
			msg += fmt.Sprintf("; %d closed (all: true lists them)", closed)
		}
		return msg, nil
	}
	out := strings.TrimRight(b.String(), "\n")
	var notes []string
	if more > 0 {
		notes = append(notes, fmt.Sprintf("%d more open", more))
	}
	if closed > 0 && !in.All {
		notes = append(notes, fmt.Sprintf("%d closed", closed))
	}
	if len(notes) > 0 {
		out += "\n[" + strings.Join(notes, " and ") + " not shown; all: true lists every session]"
	}
	return out, nil
}

// sessionDetail shows one session. Variable values are never shown: they
// may be secrets. A server without bash shows neither the directory nor
// the variables' names, which come from bash commands that audit_log
// withholds there.
func (r *registry) sessionDetail(ctx context.Context, id string) (string, error) {
	m, err := r.sessions.load(id)
	if err != nil {
		return "", err
	}
	details := r.auditDetails()
	var b strings.Builder
	field := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%-10s %s\n", k+":", v)
		}
	}
	field("id", m.ID)
	field("topic", escape(m.Topic, false))
	field("client", escape(m.Client, false))
	state := "open"
	if m.Closed != nil {
		state = "closed " + duration(time.Since(*m.Closed)) + " ago"
		if m.Expired {
			state += " (expired)"
		}
	}
	field("state", state)
	field("started", m.Created.Format(time.RFC3339)+" ("+duration(time.Since(m.Created))+" ago)")
	field("last used", m.LastUsed.Format(time.RFC3339)+" ("+duration(time.Since(m.LastUsed))+" ago)")
	if !details {
		field("cwd", withheld)
		return strings.TrimRight(b.String(), "\n"), nil
	}
	field("workspace", escape(m.Workspace, false))
	if m.Cwd != "" {
		cwd := escape(m.Cwd, false)
		if m.Closed == nil && !isDir(m.Cwd) {
			cwd += " (gone: the next call starts in the workspace)"
		}
		field("cwd", cwd)
	}
	if m.Closed == nil {
		env, err := r.sessions.env(m.ID)
		if err != nil {
			return "", err
		}
		set, unset := env.names()
		field("exports", strings.Join(set, " "))
		field("unsets", strings.Join(unset, " "))
	}
	if r.enabled("bash", true) {
		var jobs []string
		for _, j := range r.jobs.list() {
			if j.AgentSession == m.ID {
				jobs = append(jobs, fmt.Sprintf("%d (%s)", j.ID, r.jobs.state(ctx, j).Text))
			}
		}
		field("jobs", strings.Join(jobs, ", "))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (r *registry) sessionClose(ctx context.Context, _ sessionCloseIn) (string, error) {
	m, _ := sessionFrom(ctx)
	bash := r.enabled("bash", true)
	if m.Bash && !bash {
		// Its directory, variables and jobs belong to a server with a shell.
		return "", fmt.Errorf("this server does not run bash, so it cannot close session %s, which a server with bash started", m.ID)
	}
	closed, err := r.sessions.close(m.ID, false)
	if err != nil {
		if closed {
			return "", fmt.Errorf("session %s is closed; cleanup will be retried: %w", m.ID, err)
		}
		return "", err
	}
	if !closed {
		if now, err := r.sessions.load(m.ID); err == nil && now.Closed != nil {
			return "", closedErr(now, r.auditDetails())
		}
		return "", fmt.Errorf("session %s is already closed", m.ID)
	}
	// The marker prevents new calls. Check other active calls before
	// cleaning up: a background launch may still be publishing its job.
	ctx.Value(sessionKey{}).(sessionUse).release()
	activity := r.sessions.activity(m.ID)
	alone, _ := activity.TryLock()
	if alone {
		defer activity.Unlock()
	}
	var jobs []string
	var jobErr error
	if bash {
		jobs, jobErr = r.jobs.sessionJobsInUse(ctx, m)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "session %s closed: later calls with its id fail.", m.ID)
	if m.Bash {
		b.WriteString(" The variables it kept were deleted.")
	}
	removed := false
	if alone && jobErr == nil && len(jobs) == 0 && r.sessions.ownWorkspace(m) {
		removed, err = r.sessions.releaseWorkspace(m)
		if err != nil {
			return "", fmt.Errorf("session %s is closed; workspace cleanup will be retried: %w", m.ID, err)
		}
	}
	switch {
	case removed:
		fmt.Fprintf(&b, " Its workspace %s was empty and is removed.", m.Workspace)
	case isDir(m.Workspace):
		fmt.Fprintf(&b, " Its workspace %s is kept.", m.Workspace)
	}
	if jobErr != nil {
		b.WriteString(" Workspace cleanup will retry when job records can be read.")
	}
	if len(jobs) > 0 {
		// Their directory stays: an empty workspace is removed later.
		fmt.Fprintf(&b, " Workspace cleanup waits for background jobs %s to finish.", strings.Join(jobs, ", "))
	}
	return b.String(), nil
}
