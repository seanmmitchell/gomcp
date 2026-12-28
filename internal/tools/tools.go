// Package tools implements the gomcp tool set: a shell with background
// jobs, file tools, a wait primitive, read-only views of the host (health,
// processes, services, the journal, the network and installed packages)
// and the audit log of past tool calls.
//
// Tools run as the user the server runs as. Paths may start with ~ and
// relative paths are resolved against that user's home directory. Every
// tool returns plain text, clipped to Config.MaxOutput bytes, so the result
// reads well in any MCP client.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config controls the tool set.
type Config struct {
	// MaxOutput is the most bytes of text a tool returns; longer output is
	// elided from the middle. Default 100000.
	MaxOutput int
	// DefaultTimeout and MaxTimeout bound a foreground bash call. Defaults
	// 15m and 24h.
	DefaultTimeout      time.Duration
	MaxTimeout          time.Duration
	BackgroundOnTimeout bool // default handoff policy for Bash and eligible native tools
	// JobHandoff bounds the initial wait for Bash, separately from
	// its execution limit. Zero selects 15s, negative disables early handoff.
	JobHandoff time.Duration
	// WaitTimeout and WaitMaxTimeout bound wait_for. Defaults 60s and 2h:
	// it is for an agent's next step, not for long waits (a background job
	// is).
	WaitTimeout    time.Duration
	WaitMaxTimeout time.Duration
	// JobTimeout is how long a background job runs before it is stopped,
	// unless its call asks for another limit: 0 means 7 days, a negative
	// value no limit. JobMaxTimeout, if positive, caps every job, including
	// one that asks for no limit; 0 or negative allows any limit.
	JobTimeout    time.Duration
	JobMaxTimeout time.Duration
	// Shell is the command the bash tool runs the command string with, e.g.
	// ["bash", "-lc"]. Empty picks bash -lc, else sh -c (PowerShell on
	// Windows without bash).
	Shell []string
	// ReadOnly disables the tools that change the host: bash and its job
	// tools, write_file and edit_file.
	ReadOnly bool
	// Disabled names tools to leave out. Disabling bash also disables the
	// job tools.
	Disabled []string
	// Sudo runs the privileged read-only helpers (journalctl, systemctl
	// status, ss) through `sudo -n` when the server is not root, so they see
	// every unit, log and socket owner. Needs passwordless sudo.
	Sudo bool
	// DataDir holds background job state (DataDir/jobs), which wait_for
	// reads even with the job tools off. Register needs it to serve: there
	// is no default, since a shared one such as /tmp/gomcp could be created
	// first by another user. Keep it private to the user (see
	// internal/privfs). On a server without bash the file tools and
	// wait_for refuse paths in it (see PrivatePaths), but wait_for job
	// still reads the job records there.
	DataDir string
	// PrivatePaths are files or directories of gomcp's own state outside
	// DataDir, such as a SQLite audit database kept elsewhere with its
	// -wal, -shm and -journal files. On a server without bash, unless
	// AuditLogDetails, the file tools and wait_for refuse DataDir and
	// these paths, also through a symlink (or a hard link to DataDir's
	// audit.db and to these), and find_files, search_text and
	// list_directory leave them out: they hold the job logs and audit
	// records of every gomcp sharing them, what audit_log withholds there.
	// They refuse the paths that open a file by number, /dev/fd/N and
	// /proc/<pid>/fd/N, as well.
	PrivatePaths []string
	// TmuxSocket names the private tmux server jobs run on (tmux -L).
	// Default "gomcp".
	TmuxSocket string
	// JobBackend is "tmux", "pipe" or "auto" (default: tmux when installed).
	JobBackend string
	// Audit records every tool call and serves audit_log. Nil records
	// nothing and leaves audit_log out.
	Audit Audit `json:"-"`
	// AuditRequired refuses a call whose start cannot be recorded in the
	// audit log, instead of running it unrecorded: every call but
	// audit_log, which only reads the log and is recorded when it ends.
	AuditRequired bool
	// AuditAllHosts lets audit_log show the calls of other hosts sharing
	// the audit database; by default it shows only this host's.
	AuditAllHosts bool
	// AuditLogDetails lets audit_log show the output, errors and
	// arguments of every call on a server without bash (ReadOnly), which
	// by default withholds them, and lets its file tools open DataDir and
	// PrivatePaths.
	AuditLogDetails bool
	// Transport ("stdio" or "http") and Remote (the client address for
	// stdio, e.g. from SSH_CONNECTION) are stored with each audit record.
	Transport string
	Remote    string
	// Logger receives one line per tool call. Nil discards.
	Logger *slog.Logger `json:"-"`
	// Calls, if set, tracks the calls in flight so the server can cancel
	// and wait for them on shutdown (see Calls).
	Calls *Calls `json:"-"`
	// Forward hands accepted tools to their execution process. Nil runs them here.
	Forward func(context.Context, Invocation) (string, error) `json:"-"`
	// WaitMode says where wait_for port and url may connect: WaitModeLocal
	// (the default, and what "" means) is this host only (loopback and its
	// own addresses), WaitModeAllow adds WaitTargets, WaitModeBlock allows
	// all but WaitTargets and WaitModeOpen allows any. CheckWaitRules
	// validates the two together; WaitMode is set by --wait-mode.
	WaitMode WaitMode
	// WaitTargets are the destinations WaitModeAllow lets wait_for port and
	// url reach, or WaitModeBlock keeps them from: IP addresses, CIDRs, host
	// names (in allow, allowed whatever they resolve to) or "*".
	// CheckWaitRules validates them for a mode; CheckWaitTargets alone.
	WaitTargets []string
	// Mode is ModeStateless (the default: every call stands alone) or
	// ModeStateful: agents open a session with session_start and pass its
	// id to every other tool; the session has a workspace directory and
	// keeps the working directory and exported variables of its bash calls
	// (see sessions.go).
	Mode string
	// WorkspaceDir is where stateful mode creates each session's workspace,
	// WorkspaceDir/<id>. Default ~/gomcp-workspaces; there is none without
	// a home directory.
	WorkspaceDir string
	// SessionIdle closes a session unused for this long (see
	// WatchSessions), and removes the record of one closed this long ago.
	// Default 7 days; negative for never.
	SessionIdle time.Duration
}

// The modes of Config.Mode.
const (
	ModeStateless = "stateless"
	ModeStateful  = "stateful"
)

// WorkspaceDir is the absolute directory stateful mode creates the
// sessions' workspaces in: cfg.WorkspaceDir or its default. "" without a
// home directory, where it must be set.
func WorkspaceDir(cfg Config) string {
	dir := cfg.withDefaults().WorkspaceDir
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// stateful reports whether c serves sessions.
func (c Config) stateful() bool { return c.Mode == ModeStateful }

func (c Config) withDefaults() Config {
	if c.MaxOutput <= 0 {
		c.MaxOutput = 100_000
	}
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = 15 * time.Minute
	}
	if c.MaxTimeout <= 0 {
		c.MaxTimeout = 24 * time.Hour
	}
	c.DefaultTimeout = min(c.DefaultTimeout, c.MaxTimeout)
	if c.JobHandoff == 0 {
		c.JobHandoff = DefaultJobHandoff
	}
	if c.WaitTimeout <= 0 {
		c.WaitTimeout = time.Minute
	}
	if c.WaitMaxTimeout <= 0 {
		c.WaitMaxTimeout = 2 * time.Hour
	}
	c.WaitTimeout = min(c.WaitTimeout, c.WaitMaxTimeout)
	if c.JobTimeout == 0 {
		c.JobTimeout = 7 * 24 * time.Hour
	}
	if c.JobMaxTimeout < 0 {
		c.JobMaxTimeout = 0
	}
	if c.JobMaxTimeout > 0 && (c.JobTimeout < 0 || c.JobTimeout > c.JobMaxTimeout) {
		c.JobTimeout = c.JobMaxTimeout
	}
	if len(c.Shell) == 0 {
		c.Shell = defaultShell()
	}
	if c.TmuxSocket == "" {
		c.TmuxSocket = "gomcp"
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Mode == "" {
		c.Mode = ModeStateless
	}
	if h, err := os.UserHomeDir(); c.WorkspaceDir == "" && err == nil && h != "" {
		c.WorkspaceDir = filepath.Join(h, "gomcp-workspaces")
	}
	if c.SessionIdle == 0 {
		c.SessionIdle = 7 * 24 * time.Hour
	}
	return c
}

// Info describes one tool of the set.
type Info struct {
	Name     string
	Title    string
	Mutating bool // changes the host
	Enabled  bool
}

// Mutating lists the tools --read-only turns off (with job_output and
// job_list, which need bash). session_close is one: it deletes what a
// session kept; sessions on a read-only server end by idle expiry.
var Mutating = []string{"bash", "job_input", "job_kill", "write_file", "edit_file", "session_close"}

// Names lists every tool in the order they are registered.
var Names = []string{
	"guest_health", "bash", "job_output", "job_input", "job_kill", "job_list", "wait_for",
	"read_file", "write_file", "edit_file", "list_directory", "file_info", "find_files", "search_text",
	"list_processes", "service_status", "journal", "network_info", "list_packages", "audit_log",
	"session_start", "session_list", "session_close",
}

// Register adds the enabled tools to s and returns their names. It fails on
// an unknown name in cfg.Disabled.
func Register(s *mcp.Server, cfg Config) ([]string, error) {
	switch cfg.JobBackend {
	case "", "auto", "tmux", "pipe":
	default:
		return nil, fmt.Errorf("job backend %q: use auto, tmux or pipe", cfg.JobBackend)
	}
	switch cfg.Mode {
	case "", ModeStateless, ModeStateful:
	default:
		return nil, fmt.Errorf("mode %q: use %s or %s", cfg.Mode, ModeStateless, ModeStateful)
	}
	if cfg.JobBackend == "tmux" && !have("tmux") {
		return nil, fmt.Errorf("job backend tmux: tmux is not installed")
	}
	if s != nil && cfg.DataDir == "" {
		return nil, fmt.Errorf("no data directory for the job state (Config.DataDir)")
	}
	for _, d := range cfg.Disabled {
		if !slices.Contains(Names, d) {
			return nil, fmt.Errorf("unknown tool %q (tools: %s)", d, strings.Join(Names, ", "))
		}
		if cfg.Mode == ModeStateful && strings.HasPrefix(d, "session_") {
			return nil, fmt.Errorf("%s cannot be turned off in stateful mode: the other tools need a session", d)
		}
	}
	r := newRegistry(s, cfg)
	if s != nil && r.cfg.stateful() && r.enabled("bash", true) {
		if r.cfg.WorkspaceDir == "" {
			return nil, errors.New("stateful mode needs a directory for the sessions' workspaces: there is no home directory, so set --workspace-dir")
		}
		if !posixShell(r.cfg.Shell) {
			r.cfg.Logger.Warn("stateful mode: the shell is not a POSIX shell, so sessions keep no cd or exported variables between bash calls; "+
				"--shell with bash -lc (on Windows, Git Bash's bin\\bash.exe) keeps them", "shell", strings.Join(r.cfg.Shell, " "))
		}
	}
	r.addAll()
	if s != nil {
		s.AddReceivingMiddleware(r.auditRejections)
	}
	var names []string
	for _, i := range r.infos {
		if i.Enabled {
			names = append(names, i.Name)
		}
	}
	return names, nil
}

// WatchSessions closes, in stateful mode, the sessions left unused for
// their idle limit (cfg.SessionIdle of the server that started them),
// checking every minute until ctx ends; it removes the records of sessions
// closed that long ago, and the call records of bash calls that a gomcp
// that died left behind. It covers the sessions of every gomcp process
// that shares cfg's data directory. In stateless mode it returns at once:
// sessions then keep their variables until a stateful gomcp runs again.
func WatchSessions(ctx context.Context, cfg Config) {
	r := newRegistry(nil, cfg)
	if !r.cfg.stateful() {
		return
	}
	idle := max(r.cfg.SessionIdle, 0)
	// A call record without a deadline is older than any call that can
	// still be running.
	stale := r.cfg.MaxTimeout + time.Hour
	busy := func(m sessionMeta) bool {
		jobs, err := r.jobs.sessionJobsInUse(ctx, m)
		return err != nil || len(jobs) != 0
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		for _, id := range r.sessions.sweep(time.Now(), idle, stale, busy) {
			r.cfg.Logger.Info("session expired", "session", id, "idle", FormatDuration(idle))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// WatchJobs stops background jobs that pass their time limit, checking
// every minute until ctx ends. It covers the jobs of every gomcp process
// that shares cfg's data directory. With bash turned off it returns at once.
func WatchJobs(ctx context.Context, cfg Config) {
	r := newRegistry(nil, cfg)
	if !r.enabled("bash", true) {
		return
	}
	r.jobs.watch(ctx, time.Minute, r.cfg.Logger)
}

// List describes every tool and whether cfg enables it.
func List(cfg Config) []Info {
	r := newRegistry(nil, cfg)
	r.addAll()
	return r.infos
}

type registry struct {
	server *mcp.Server // nil when only listing
	cfg    Config
	infos  []Info
	jobs   *jobManager
	host   string
	// sessions is the session store (stateful mode; unused otherwise).
	sessions    *sessionStore
	execute     map[string]func(context.Context, Invocation) (string, error)
	jobHandlers map[string]func(context.Context, json.RawMessage) (string, error)
}

func newRegistry(s *mcp.Server, cfg Config) *registry {
	cfg = cfg.withDefaults()
	host, _ := os.Hostname()
	return &registry{
		server: s,
		cfg:    cfg,
		jobs:   newJobManager(filepath.Join(cfg.DataDir, "jobs"), cfg.TmuxSocket, cfg.JobBackend, cfg.Shell),
		host:   host,

		sessions: newSessionStore(filepath.Join(cfg.DataDir, "sessions"), cfg.WorkspaceDir, cfg.SessionIdle),
	}
}

func (r *registry) addAll() {
	r.addHealth()
	r.addBash()
	r.addJobs()
	r.addWait()
	r.addFiles()
	r.addSearch()
	r.addProcesses()
	r.addServices()
	r.addNetwork()
	r.addPackages()
	r.addAudit()
	r.addSessions()
	sort.SliceStable(r.infos, func(a, b int) bool {
		return slices.Index(Names, r.infos[a].Name) < slices.Index(Names, r.infos[b].Name)
	})
}

func (r *registry) enabled(name string, mutating bool) bool {
	if mutating && r.cfg.ReadOnly {
		return false
	}
	if strings.HasPrefix(name, "job_") && !r.enabled("bash", true) {
		return false // jobs are started by bash
	}
	if name == "audit_log" && r.cfg.Audit == nil {
		return false
	}
	if strings.HasPrefix(name, "session_") {
		// Served in stateful mode only, and there always: without them
		// no other tool can be called.
		return r.cfg.stateful()
	}
	return !slices.Contains(r.cfg.Disabled, name)
}

// bashHinted is a refusal that the bash tool is not subject to: add ends
// its message with hint (such as "use the bash tool") on a server where
// the bash tool is enabled, and only there.
type bashHinted struct {
	err  error
	hint string
}

func bashHint(err error, hint string) error { return &bashHinted{err, hint} }

func (e *bashHinted) Error() string { return e.err.Error() }
func (e *bashHinted) Unwrap() error { return e.err }

// add registers one tool whose handler returns text. A returned error
// becomes a tool error result (isError) carrying the message (with its
// bashHint where bash is enabled). Every call is logged and, with an Audit
// store, recorded.
func add[In any](r *registry, t *mcp.Tool, mutating bool, fn func(context.Context, In) (string, error)) {
	on := r.enabled(t.Name, mutating)
	bash := r.enabled("bash", true)
	r.infos = append(r.infos, Info{Name: t.Name, Title: t.Title, Mutating: mutating, Enabled: on})
	if (r.server == nil && r.execute == nil) || !on {
		return
	}
	if t.Annotations == nil {
		t.Annotations = &mcp.ToolAnnotations{Title: t.Title, ReadOnlyHint: !mutating, OpenWorldHint: ptr(false)}
		if mutating {
			t.Annotations.DestructiveHint = ptr(true)
		}
	}
	// In stateful mode most tools need
	// the caller's session as its session argument, which add checks: the
	// tool finds the session in its context (see sessionFrom).
	free := slices.Contains(sessionFree, t.Name)
	inSession := r.cfg.stateful() && !free
	schema, err := inputSchema[In](r.cfg.stateful(), free, r.enabled("bash", true))
	if err != nil {
		panic(fmt.Sprintf("tool %s: %v", t.Name, err)) // a tool's input type is wrong
	}
	t.InputSchema = schema
	log, max := r.cfg.Logger, r.cfg.MaxOutput
	handle := func(ctx context.Context, req *mcp.CallToolRequest, in In, origin Invocation) (string, error) {
		ctx, cancelReq := linkRequest(ctx)
		defer cancelReq()
		ctx, done, err := r.cfg.Calls.begin(ctx)
		defer done() // after the call is recorded
		start := time.Now()
		// The record and the log show the arguments the tool runs with,
		// not the client's raw JSON.
		args, argErr := callArgs(req, in)
		if err == nil {
			err = argErr
		}
		// The session the call is recorded under: the caller's, or for
		// session_start the one it starts, whose id is reserved now so the
		// record carries it.
		var session string
		switch {
		case inSession || (r.cfg.stateful() && t.Name == "guest_health" && sessionArg(req) != ""):
			session = sessionArg(req)
			if err == nil {
				ctx, err = r.useSession(ctx, session)
				if err == nil {
					defer ctx.Value(sessionKey{}).(sessionUse).release()
				}
			}
		case t.Name == "session_start" && r.cfg.stateful():
			if err == nil {
				session, err = r.sessions.reserve()
				ctx = context.WithValue(ctx, newSessionKey{}, newSession{id: session, client: origin.Client})
			}
		case r.cfg.stateful():
			if a := sessionArg(req); validSessionID(a) {
				session = a
			}
		}
		// The call is recorded before it runs, so it leaves a trace even
		// if gomcp dies during it. With --audit-required it does not run
		// unless that worked. (audit_log, which only reads the log, is
		// recorded when it ends: it would list itself as running.)
		rec := r.record(origin, t.Name, args, session, start, err == nil && t.Name != "audit_log")
		if err == nil && rec != nil {
			err = rec.err
			if err != nil && t.Name == "session_start" {
				r.sessions.discard(session) // not started
			}
		}
		if err == nil {
			// Cancelled while its start was being recorded: too late to
			// start it now.
			if why := r.cancelled(ctx); why != nil {
				err = fmt.Errorf("not run: %w", why)
			}
		}
		var (
			out     string
			elapsed time.Duration // the time the tool ran: 0 if it did not run
		)
		if err == nil { // else refused, not run
			ran := time.Now()
			out, err = fn(ctx, in)
			elapsed = time.Since(ran)
			if h := (*bashHinted)(nil); bash && errors.As(err, &h) {
				err = fmt.Errorf("%w; %s", err, h.hint)
			}
			if err != nil && stoppedByShutdown(ctx) {
				// The tool may have failed because of the shutdown or on its
				// own; say only that it happened during it.
				err = fmt.Errorf("while gomcp was shutting down: %w", err)
			} else if err != nil && ctx.Err() != nil && ClientGone(ctx) {
				// Stopped because its HTTP request ended (see linkRequest).
				err = fmt.Errorf("%w: %w", ErrClientGone, err)
			}
		}
		// A failed call may return the output it had so far (bash when it
		// is stopped): it is recorded as output, under --audit-output.
		out = clip(out, max)
		// Record before logging: a log write that fails or kills gomcp
		// (stderr gone with the SSH client) must not cost the record.
		rec.finish(elapsed, out, err)
		attrs := []any{"tool", t.Name}
		if session != "" {
			attrs = append(attrs, "session", clipLine(session, 64))
		}
		attrs = append(attrs, "args", clip(args, 512), "duration", elapsed.Round(time.Millisecond), "bytes", len(out))
		if err != nil {
			log.Warn("tool call failed", append(attrs, "error", clip(err.Error(), 1024))...)
		} else {
			log.Info("tool call", attrs...)
		}
		return out, err
	}
	if r.execute != nil {
		r.execute[t.Name] = func(ctx context.Context, call Invocation) (string, error) {
			var in In
			if len(call.Arguments) > 0 {
				if err := json.Unmarshal(call.Arguments, &in); err != nil {
					return "", err
				}
			}
			req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: t.Name, Arguments: call.Arguments}}
			return handle(ctx, req, in, call)
		}
		return
	}
	mcp.AddTool(r.server, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if dispatched, ok := ctx.Value(dispatchKey{}).(*bool); ok {
			*dispatched = true
		}
		call := r.origin(req)
		call.Tool, call.Arguments = t.Name, req.Params.Arguments
		var out string
		var err error
		if r.cfg.Forward != nil && t.Name != "guest_health" && t.Name != "audit_log" && t.Name != "session_list" {
			ctx, unlink := linkRequest(ctx)
			defer unlink()
			ctx, done, beginErr := r.cfg.Calls.begin(ctx)
			defer done()
			if beginErr != nil {
				// Shutdown is permanent. The local handler will see the same
				// refusal and record it without invoking the tool or worker.
				_, err = handle(ctx, req, in, call)
				return nil, nil, err
			}
			out, err = r.cfg.Forward(ctx, call)
		} else {
			out, err = handle(ctx, req, in, call)
		}
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil, nil
	})
}

// origin identifies a request independently of its untrusted tool arguments.
func (r *registry) origin(req *mcp.CallToolRequest) Invocation {
	call := Invocation{Client: clientName(req), Remote: r.cfg.Remote}
	if req.Session != nil {
		call.Session = req.Session.ID()
	}
	if req.Extra != nil && req.Extra.Header.Get(RemoteHeader) != "" {
		call.Remote = req.Extra.Header.Get(RemoteHeader)
	}
	return call
}

// ClientGone reports whether the HTTP request a call came in on has ended
// (see linkRequest): the client aborted it or went away. It asks the
// request itself, as the call's context may have ended with another cause
// first.
func ClientGone(ctx context.Context) bool {
	req, ok := ctx.Value(requestKey{}).(context.Context)
	return (ok && req.Err() != nil) || errors.Is(context.Cause(ctx), ErrClientGone)
}

// cancelled tells why a call must not start any more, or returns nil:
// gomcp is shutting down, the client went away, or the call's context
// ended otherwise. The shutdown and the end of the request reach the
// call's context from goroutines of their own, a moment later, so they
// are asked first.
func (r *registry) cancelled(ctx context.Context) error {
	switch {
	case r.cfg.Calls != nil && r.cfg.Calls.ctx.Err() != nil:
		return errShutdown
	case ClientGone(ctx):
		return ErrClientGone
	case ctx.Err() != nil:
		return context.Cause(ctx)
	}
	return nil
}

// RemoteHeader carries the HTTP client's address from the transport to the
// audit record (the transport sets it; clients cannot).
const RemoteHeader = "X-Gomcp-Remote-Addr"

func (r *registry) callRecord(origin Invocation, tool, args, session string, start time.Time) CallRecord {
	return CallRecord{
		Started:   start.UTC(),
		Host:      r.host,
		Tool:      tool,
		Args:      args,
		Transport: r.cfg.Transport,
		Remote:    origin.Remote,
		Client:    origin.Client,
		Session:   origin.Session,
		PID:       os.Getpid(),

		AgentSession: clipLine(session, 64),
	}
}

// record starts the audit record of a call, if there is an audit store;
// finish completes it. With early set and a store that records calls in
// two steps (CallStarter), the start is written now, before the tool runs.
// If that fails the call runs anyway and is recorded whole when it ends,
// unless Config.AuditRequired refuses it (the error is set).
func (r *registry) record(origin Invocation, tool, args, session string, start time.Time, early bool) *auditCall {
	if r.cfg.Audit == nil {
		return nil
	}
	c := r.callRecord(origin, tool, args, session, start)
	a := &auditCall{r: r, rec: c}
	s, ok := r.cfg.Audit.(CallStarter)
	if !ok || !early {
		return a
	}
	// Record even when the client goes away.
	hung, err := retryOnce(auditWriteTimeout, func(ctx context.Context) error {
		id, err := s.Begin(ctx, c)
		a.id = id
		return err
	})
	a.hung = hung
	if err != nil {
		a.id = 0
		r.cfg.Logger.Error("audit: recording the start of the call failed", "tool", tool, "args", clip(args, 512),
			"client", c.Client, "remote", c.Remote, "error", err)
		if r.cfg.AuditRequired {
			a.err = fmt.Errorf("not run: this server records every call in its audit log before running it, and recording this one failed: %w", err)
		}
	}
	return a
}

func ptr[T any](v T) *T { return &v }
