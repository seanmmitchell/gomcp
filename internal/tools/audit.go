package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// CallRecord is one tool call in the audit log.
type CallRecord struct {
	ID       int64
	Started  time.Time
	Finished time.Time // wall clock when the result became available; zero for unfinished or legacy rows
	Duration time.Duration
	Host     string
	Tool     string
	Args     string // the arguments the call ran with, as JSON
	OK       bool
	Error    string
	Output   string // possibly shortened by the store
	Client   string // MCP client name and version
	Session  string // MCP session id (HTTP)
	// AgentSession is the gomcp session (session_start, stateful mode)
	// the call was made in; empty without one.
	AgentSession string
	Remote       string // client address
	Transport    string // stdio or http
	PID          int    // the gomcp process that ran the call
	// State is empty for a call that ended. A call whose start was recorded
	// but not its end is StateRunning, StateInterrupted or StateUnfinished.
	State string
}

// The states of a call that has no result in the audit log.
const (
	StateRunning     = "running"     // its gomcp process is still there
	StateInterrupted = "interrupted" // its gomcp process is gone: killed, crashed or restarted during the call, or it could not store the result
	StateUnfinished  = "unfinished"  // the store cannot tell which (e.g. the call ran on another host)
)

// AuditQuery selects records, newest first.
type AuditQuery struct {
	Tool     string
	Host     string
	Since    time.Time
	Failed   bool   // only calls that failed or did not finish
	Contains string // in the arguments, output or error
	// AgentSession keeps to the calls made in this gomcp session.
	AgentSession string
	Limit        int
	ID           int64 // a single record
	BeforeID     int64 // only records with a smaller ID (0 starts at the newest)
}

// Activity summarizes live work on this host, excluding health checks.
type Activity struct {
	Calls, Processes, Sessions, Unverified int
}
type ActivityStore interface {
	Activity(context.Context) (Activity, error)
}

// Audit stores tool calls and answers queries (internal/audit implements
// it with SQLite or PostgreSQL).
type Audit interface {
	Record(ctx context.Context, c CallRecord) error
	Query(ctx context.Context, q AuditQuery) ([]CallRecord, error)
}

// CallStarter is an Audit that records a call in two steps: Begin when it
// starts, before the tool runs, and Finish with the result when it ends. A
// call cut short by the death of gomcp still leaves a record of what ran.
type CallStarter interface {
	Begin(ctx context.Context, c CallRecord) (id int64, err error)
	Finish(ctx context.Context, id int64, c CallRecord) error
}

// SharedAudit is an Audit that tells whether other hosts may record into
// it too (one PostgreSQL database for several hosts) or only this one (a
// SQLite file). audit_log keeps to this host's calls in a shared store, or
// in one that cannot tell; in a store of this machine's own it also shows
// the calls recorded under an earlier hostname.
type SharedAudit interface {
	Shared() bool
}

const (
	// maxContains bounds audit_log's contains: the store's search costs
	// about its length times the size of the text it searches.
	maxContains = 512
	// auditQueryTimeout bounds an audit_log query.
	auditQueryTimeout = 20 * time.Second
	// withheld stands for what audit_log does not show on a server without
	// bash (see auditDetails).
	withheld = "[withheld on this server]"
)

// auditWriteTimeout bounds each write of a call's record, so a slow store
// holds a call up by about that much at its start and at its end; after a
// start that waited it out, the end waits a fifth of it. (A variable for
// the tests.)
var auditWriteTimeout = 5 * time.Second

type auditIn struct {
	BeforeID *int64 `json:"before_id,omitempty" jsonschema:"list matching calls with IDs below this exclusive cursor; keep the same filters when requesting the next page"`
	ID       int64  `json:"id,omitempty" jsonschema:"show one call in full: arguments, error and output"`
	Tool     string `json:"tool,omitempty" jsonschema:"only calls of this tool"`
	Since    string `json:"since,omitempty" jsonschema:"only calls this recent: 30m, 24h, 7d (default 7d)"`
	Failed   bool   `json:"failed,omitempty" jsonschema:"only calls that failed or did not finish"`
	Contains string `json:"contains,omitempty" jsonschema:"only calls whose arguments, output or error contain this text (at most 512 bytes)"`
	Host     string `json:"host,omitempty" jsonschema:"only calls on this host, in an audit database shared by several hosts (other hosts only if the server allows it)"`
	// Not "session": in stateful mode that is the caller's own session.
	InSession string `json:"in_session,omitempty" jsonschema:"only calls made in this gomcp session (an id like s1a2b3c4d5e6f, as the SESSION column shows)"`
	Limit     int    `json:"limit,omitempty" jsonschema:"most calls per page (default 50, max 1000)"`
}

// withheldArgsText lists withheldArgs for audit_log's description, without
// session_close: its only argument is the session id, not a command, text,
// file contents, URL or search.
func withheldArgsText() string {
	return strings.Join(slices.DeleteFunc(slices.Clone(withheldArgs), func(n string) bool { return strings.HasPrefix(n, "session_") }), ", ")
}

func (r *registry) addAudit() {
	desc := "Search the audit log of tool calls made on this host by any MCP client, in this or " +
		"earlier connections: when, which tool, arguments, success, duration and client. Use it to see " +
		"what was already done or changed here before acting. id shows one call in full with its output. " +
		"A call is recorded when it starts: one without a result is RUNNING, INTERRUPTED when gomcp " +
		"stopped during it, or UNFINISHED when that cannot be told."
	if r.auditDetails() {
		desc += " It shows the arguments and output of every client's calls."
	} else {
		desc += " This server does not run bash, so audit_log withholds the output and errors of every call " +
			"and the arguments of " + withheldArgsText() + " (commands, typed text, file contents, " +
			"URLs and searches), and contains is not available. For the same reason the file tools and wait_for " +
			"refuse paths in gomcp's data directory and audit database here, which hold them and the output of " +
			"background jobs; wait_for with job still tells whether a job recorded there has ended, and how."
	}
	if r.cfg.AuditAllHosts {
		desc += " host shows the calls of another host sharing the audit database."
	}
	add(r, &mcp.Tool{
		Name:        "audit_log",
		Title:       "Review past tool calls",
		Description: desc,
	}, false, r.auditLog)
}

// ParseSince turns 30m, 24h or 7d into a duration.
func ParseSince(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.ParseInt(n, 10, 64)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		// A larger count would overflow (and wrap to a short duration).
		if days > int64(math.MaxInt64/(24*time.Hour)) {
			return 0, fmt.Errorf("duration %q is too long: at most %dd", s, int64(math.MaxInt64/(24*time.Hour)))
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("bad duration %q: use 30m, 24h or 7d", s)
	}
	return d, nil
}

// auditDetails reports whether audit_log shows the output, errors and
// arguments of every call. A server without bash (--read-only) withholds
// them unless Config.AuditLogDetails: the calls of a full-access client on
// the same host (sharing the data directory) hold what its own clients may
// not read, such as sudo output, text typed into a job or written files.
// Without them the file tools keep out of the data directory and the audit
// database too (see private). With bash a client can read them itself.
func (r *registry) auditDetails() bool {
	return r.cfg.AuditLogDetails || r.enabled("bash", true)
}

// sharedAudit reports whether other hosts may record into the audit store.
func (r *registry) sharedAudit() bool {
	s, ok := r.cfg.Audit.(SharedAudit)
	return !ok || s.Shared()
}

// withheldArgs lists the tools whose arguments audit_log withholds without
// auditDetails: those that change the host (commands, typed text, file
// contents), wait_for (a url may carry a password or token) and audit_log
// (the text other clients searched for).
var withheldArgs = append(slices.Clone(Mutating), "wait_for", "audit_log")

// withhold blanks what audit_log does not show without auditDetails.
func withhold(c CallRecord) CallRecord {
	if c.Args != "" && slices.Contains(withheldArgs, c.Tool) {
		c.Args = withheld
	}
	if c.Error != "" {
		c.Error = withheld
	}
	if c.Output != "" {
		c.Output = withheld
	}
	return c
}

// FormatDuration writes d the way ParseSince reads it: 7d for whole days
// from two days up, else 15m, 24h, 1h30m or 90s.
func FormatDuration(d time.Duration) string {
	const day = 24 * time.Hour
	if d >= 2*day && d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	s := d.String()
	if t, ok := strings.CutSuffix(s, "m0s"); ok {
		s = t + "m"
	}
	if t, ok := strings.CutSuffix(s, "h0m"); ok {
		s = t + "h"
	}
	return s
}

func (r *registry) auditLog(ctx context.Context, in auditIn) (string, error) {
	if len(in.Contains) > maxContains {
		return "", fmt.Errorf("contains is %d bytes long: at most %d", len(in.Contains), maxContains)
	}
	details := r.auditDetails()
	if in.Contains != "" && !details {
		// It would tell, match by match, what this server withholds.
		return "", errors.New("contains is not available on this server: it would search the output and arguments audit_log withholds here; list calls by tool and since instead")
	}
	q := AuditQuery{ID: in.ID, Tool: in.Tool, Host: in.Host, AgentSession: in.InSession, Failed: in.Failed, Contains: in.Contains, Limit: in.Limit}
	if in.BeforeID != nil {
		if *in.BeforeID < 1 || in.ID != 0 {
			return "", errors.New("before_id must be positive and can only be used when listing calls without id")
		}
		q.BeforeID = *in.BeforeID
	}
	if !r.cfg.AuditAllHosts && r.sharedAudit() {
		// In a database shared by several hosts, the other hosts' calls
		// (their arguments and output) are not for this host's clients.
		if in.Host != "" && in.Host != r.host {
			return "", fmt.Errorf("audit_log shows only the calls on this host (%s)", r.host)
		}
		q.Host = r.host // for id too: another host's record is not found
	}
	if in.ID == 0 {
		since := in.Since
		if since == "" {
			since = "7d"
		}
		d, err := ParseSince(since)
		if err != nil {
			return "", err
		}
		q.Since = time.Now().Add(-d)
		if q.Limit <= 0 {
			q.Limit = 50
		}
		q.Limit = min(q.Limit, 1000) + 1 // one extra match tells us whether to offer a next page
	}
	qctx, cancel := context.WithTimeout(ctx, auditQueryTimeout)
	defer cancel()
	recs, err := r.cfg.Audit.Query(qctx, q)
	if err != nil {
		if ctx.Err() == nil && qctx.Err() != nil {
			return "", fmt.Errorf("the audit query took longer than %s: narrow it with tool or since, or search for shorter text", auditQueryTimeout)
		}
		return "", fmt.Errorf("querying the audit log: %w", err)
	}
	if !details {
		for i := range recs {
			recs[i] = withhold(recs[i])
		}
	}
	if in.ID != 0 {
		if len(recs) == 0 {
			return "", fmt.Errorf("no audit record %d", in.ID)
		}
		return FormatRecord(recs[0]), nil
	}
	if len(recs) == 0 {
		return "no matching tool calls", nil
	}
	// Keep entire rows visible. The generic response cap elides the middle,
	// which would otherwise skip rows when a client follows the cursor.
	for n := min(len(recs), q.Limit-1); ; n = (n + 1) / 2 {
		footer := fmt.Sprintf("\n[%d calls, newest first; audit_log with id shows one in full]", n)
		if n < len(recs) {
			footer += fmt.Sprintf("\n[next page with the same filters: before_id=%d]", recs[n-1].ID)
		}
		page := FormatRecords(recs[:n]) + footer
		if len(page) <= r.cfg.MaxOutput {
			return page, nil
		}
		if n == 1 {
			// Even one table row is too wide. Its ID still opens the full record.
			row := fmt.Sprintf("id=%d", recs[0].ID)
			if len(recs) > 1 {
				row += fmt.Sprintf(" before_id=%d", recs[0].ID)
			}
			if len(row) > r.cfg.MaxOutput {
				return "", errors.New("max-output is too small for an audit record ID and its pagination cursor")
			}
			return row, nil
		}
	}
}

// FormatRecords renders records as a table, one line each. Stored values
// are escaped (see escape), so none can break a row or add one.
func FormatRecords(recs []CallRecord) string {
	// The SESSION column is there when a call was made in a gomcp session
	// (stateful mode), so a log without any reads as before.
	sessions := slices.ContainsFunc(recs, func(c CallRecord) bool { return c.AgentSession != "" })
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	if sessions {
		fmt.Fprintln(tw, "ID\tTIME (UTC)\tHOST\tSESSION\tTOOL\tRESULT\tTOOK\tCLIENT\tARGUMENTS")
	} else {
		fmt.Fprintln(tw, "ID\tTIME (UTC)\tHOST\tTOOL\tRESULT\tTOOK\tCLIENT\tARGUMENTS")
	}
	for _, c := range recs {
		took := "-"
		if c.State == "" {
			took = c.Duration.Round(time.Millisecond).String()
		}
		host := orDash(escape(c.Host, false))
		if sessions {
			host += "\t" + orDash(escape(c.AgentSession, false))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Started.UTC().Format("2006-01-02 15:04:05"),
			host, escape(c.Tool, false), outcome(c), took, orDash(escape(c.Client, false)),
			clipLine(escape(c.Args, false), 120))
	}
	tw.Flush()
	return strings.TrimRight(b.String(), "\n")
}

// FormatRecord renders one record in full. Stored values are escaped (see
// escape); the lines of a multi-line error or output are indented, so none
// can pass for a field of the record.
func FormatRecord(c CallRecord) string {
	var b strings.Builder
	field := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%-10s %s\n", k+":", v)
		}
	}
	field("id", strconv.FormatInt(c.ID, 10))
	field("time", c.Started.UTC().Format(time.RFC3339)+" ("+ago(c.Started)+")")
	field("host", escape(c.Host, false))
	field("session", escape(c.AgentSession, false))
	field("tool", escape(c.Tool, false))
	res := outcome(c)
	pid := "gomcp"
	if c.PID > 0 {
		pid = fmt.Sprintf("gomcp (pid %d)", c.PID)
	}
	switch c.State {
	case "":
	case StateRunning:
		res += ": no result yet; " + pid + " is still running it, or has yet to store its result"
	case StateInterrupted:
		res += ": no result; " + pid + " stopped before the call ended (killed, crashed or restarted), or before it could store the result"
	default:
		res += ": no result was recorded; the call is still running, or " + pid + " stopped during it or could not store the result"
	}
	field("result", res)
	if c.State == "" {
		field("took", c.Duration.Round(time.Millisecond).String())
	}
	field("client", escape(c.Client, false))
	field("remote", escape(c.Remote, false))
	field("transport", escape(c.Transport, false))
	field("mcp sess", escape(c.Session, false)) // the MCP transport's session; within the column
	field("arguments", escape(c.Args, false))
	if c.Error != "" {
		field("error", indent(escape(c.Error, true), strings.Repeat(" ", 11)))
	}
	if out := strings.TrimRight(escape(c.Output, true), "\n"); out != "" {
		b.WriteString("output:\n" + indent("  "+out, "  "))
	}
	return strings.TrimRight(b.String(), "\n")
}

// outcome names the result of a call: ok, FAILED, or its state in capitals.
func outcome(c CallRecord) string {
	switch {
	case c.State != "":
		return strings.ToUpper(c.State)
	case c.OK:
		return "ok"
	}
	return "FAILED"
}

// indent puts pad in front of every line of s but the first.
func indent(s, pad string) string {
	return strings.ReplaceAll(s, "\n", "\n"+pad)
}

// escape makes a stored value safe to print. Control characters (C0, DEL
// and C1: ESC, CR, TAB, BEL, ...), Unicode format characters (bidi
// overrides and isolates, zero-width marks), line and paragraph separators,
// other non-printing characters and invalid UTF-8 are written as Go escapes
// such as \x1b, \t or \u202e. So a value cannot break a row, pass for a
// field or another record, or reach a terminal as an escape sequence. With
// multiline, line breaks (\n and \r\n) are kept as \n.
func escape(s string, multiline bool) string {
	clean := true
	for _, r := range s {
		if !strconv.IsPrint(r) && (r != '\n' || !multiline) || r == utf8.RuneError {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case multiline && r == '\n':
			b.WriteByte('\n')
		case multiline && r == '\r' && strings.HasPrefix(s[i+1:], "\n"):
			// a CRLF line end: the \n that follows breaks the line
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case strconv.IsPrint(r):
			b.WriteString(s[i : i+n])
		case r < utf8.RuneSelf:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xFFFF:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
		i += n
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// callArgs returns the arguments a call runs with as JSON: in, the input
// the tool gets (decoded by the SDK), encoded again. So the audit record and
// the log show what ran, whatever key order, spacing or escapes the client
// sent, and a search finds it. Arguments that give a key twice are refused
// (the decoder keeps the last one, a reader of the raw text may see the
// first); the error comes with the raw arguments to record.
func callArgs(req *mcp.CallToolRequest, in any) (string, error) {
	var raw []byte
	if req != nil && req.Params != nil {
		raw = req.Params.Arguments
	}
	if err := uniqueKeys(raw); err != nil {
		return string(raw), err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(in); err != nil {
		return string(raw), fmt.Errorf("encoding the arguments: %w", err)
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// uniqueKeys checks that no JSON object in raw, at any depth, has a key
// twice, after unescaping: "a" and its escaped form are the same key.
func uniqueKeys(raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var dup *string
	var value func() error
	value = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := k.(string)
				if seen[key] {
					dup = &key
					return errors.New("duplicate key")
				}
				seen[key] = true
				if err := value(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case json.Delim('['):
			for dec.More() {
				if err := value(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return nil
	}
	err := value()
	switch {
	case dup != nil:
		return fmt.Errorf("the arguments have the key %q twice: send each key once", clipLine(*dup, 64))
	case err != nil:
		return fmt.Errorf("reading the arguments: %w", err)
	}
	return nil
}

// dispatchKey marks entry into a typed tool handler, which owns the audit
// record even when execution is forwarded to another process. The SDK returns
// the same IsError shape for an input schema rejection and a tool's own error.
type dispatchKey struct{}

func (r *registry) auditRejections(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || call.Params == nil {
			return next(ctx, method, req)
		}
		start := time.Now()
		var dispatched bool
		res, err := next(context.WithValue(ctx, dispatchKey{}, &dispatched), method, req)
		if dispatched {
			return res, err
		}
		var rpcErr *jsonrpc.Error
		result, _ := res.(*mcp.CallToolResult)
		var reason string
		switch {
		case errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeInvalidParams:
			reason = "unknown tool"
		case result != nil && result.IsError:
			reason = "invalid tool arguments"
		default:
			return res, err
		}

		// The SDK's validation message can echo an argument. Record only
		// the category and, in stateful mode, a well-formed session ID.
		var session string
		if r.cfg.stateful() {
			session = rejectedSession(call.Params.Arguments)
		}
		tool := clipLine(call.Params.Name, 128)
		origin := r.origin(call)
		r.recordRejection(ctx, origin, tool, session, start, reason)
		r.cfg.Logger.Warn("tool call rejected", "tool", tool, "reason", reason, "session", session, "client", origin.Client, "remote", origin.Remote)
		return res, err
	}
}

// Rejected arguments did not pass schema validation. Attribute the call
// only to one exact top-level "session" key. Unmarshalling into a struct
// would accept different casing and let a duplicate overwrite the first ID.
func rejectedSession(arguments json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(arguments))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return ""
	}
	var session string
	var value json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil || dec.Decode(&value) != nil {
			return ""
		}
		if key == "session" {
			if session != "" || json.Unmarshal(value, &session) != nil || !validSessionID(session) {
				return ""
			}
		}
	}
	return session
}

func (r *registry) recordRejection(ctx context.Context, origin Invocation, tool, session string, start time.Time, reason string) {
	if r.cfg.Audit == nil {
		return
	}
	_, done, err := r.cfg.Calls.begin(ctx)
	if err != nil {
		return // shutdown closed admission; the caller still logs the refusal
	}
	defer done()
	c := r.callRecord(origin, tool, "", session, start)
	c.Finished, c.Error = time.Now().UTC(), reason
	// Insert once: if the database committed but lost the reply, retrying
	// would invent a second refusal.
	writeCtx, cancel := context.WithTimeout(context.Background(), auditWriteTimeout)
	defer cancel()
	if err := r.cfg.Audit.Record(writeCtx, c); err != nil {
		r.cfg.Logger.Error("audit: recording the rejected call failed", "tool", tool, "error", err)
	}
}

// auditCall is the audit record of one call, from its start to its end.
// A nil *auditCall (no audit store) records nothing.
type auditCall struct {
	r   *registry
	rec CallRecord
	id  int64 // of the start record, 0 if there is none
	// hung is set when recording the start waited out its deadline.
	hung bool
	// err refuses the call: its start could not be recorded and the
	// server requires every call to be (Config.AuditRequired).
	err error
}

// finish records the end of the call: it completes the start record, or
// stores the whole call when there is none (the store records calls in one
// step, the call was refused before it started, or recording the start
// failed). A failure is logged with what ran, never returned: by now the
// call has run.
func (a *auditCall) finish(elapsed time.Duration, out string, callErr error) {
	if a == nil || a.err != nil {
		return // refused: the store failed just now, and the log has the call
	}
	c := a.rec
	c.Finished = time.Now().UTC() // keep the same completion time across all write attempts
	c.Duration, c.OK, c.Output = elapsed, callErr == nil, out
	if callErr != nil {
		c.Error = callErr.Error()
	}
	audit := a.r.cfg.Audit
	timeout := auditWriteTimeout
	if a.hung {
		// The store hung when the call started: do not hold the call up
		// as long again now.
		timeout /= 5
	}
	_, err := retryOnce(timeout, func(ctx context.Context) error {
		if s, ok := audit.(CallStarter); ok && a.id != 0 {
			return s.Finish(ctx, a.id, c)
		}
		return audit.Record(ctx, c)
	})
	if err != nil {
		a.r.cfg.Logger.Error("audit: recording the call failed", "tool", c.Tool, "args", clip(c.Args, 512),
			"ok", c.OK, "client", c.Client, "remote", c.Remote, "record", a.id, "error", err)
	}
}

// retryOnce runs write with a deadline of timeout, and once more after a
// short pause if it failed fast (a busy database, a dropped connection). A
// write that waited out its deadline is not tried again, and hung is set.
// A write that failed may have been stored all the same (the database got
// it, its reply was lost): the retry then stores it twice, which beats not
// at all. A second start record never gets its result and shows as
// unfinished, a second whole record as a second call.
func retryOnce(timeout time.Duration, write func(context.Context) error) (hung bool, err error) {
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		start := time.Now()
		err = write(ctx)
		hung = err != nil && ctx.Err() != nil
		cancel()
		if err == nil || hung || attempt == 2 || time.Since(start) >= time.Second {
			return hung, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
