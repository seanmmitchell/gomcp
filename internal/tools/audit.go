package tools

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// CallRecord is one tool call in the audit log.
type CallRecord struct {
	ID        int64
	Started   time.Time
	Duration  time.Duration
	Host      string
	Tool      string
	Args      string // the call's JSON arguments
	OK        bool
	Error     string
	Output    string // possibly shortened by the store
	Client    string // MCP client name and version
	Session   string // MCP session id (HTTP)
	Remote    string // client address
	Transport string // stdio or http
}

// AuditQuery selects records, newest first.
type AuditQuery struct {
	Tool     string
	Host     string
	Since    time.Time
	Failed   bool   // only failed calls
	Contains string // in the arguments, output or error
	Limit    int
	ID       int64 // a single record
}

// Audit stores tool calls and answers queries (internal/audit implements
// it with SQLite or PostgreSQL).
type Audit interface {
	Record(ctx context.Context, c CallRecord) error
	Query(ctx context.Context, q AuditQuery) ([]CallRecord, error)
}

type auditIn struct {
	ID       int64  `json:"id,omitempty" jsonschema:"show one call in full: arguments, error and output"`
	Tool     string `json:"tool,omitempty" jsonschema:"only calls of this tool"`
	Since    string `json:"since,omitempty" jsonschema:"only calls this recent: 30m, 24h, 7d (default 7d)"`
	Failed   bool   `json:"failed,omitempty" jsonschema:"only calls that failed"`
	Contains string `json:"contains,omitempty" jsonschema:"only calls whose arguments, output or error contain this text"`
	Host     string `json:"host,omitempty" jsonschema:"only calls on this host (for a database shared by several hosts)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"most calls to list (default 50)"`
}

func (r *registry) addAudit() {
	add(r, &mcp.Tool{
		Name:  "audit_log",
		Title: "Review past tool calls",
		Description: "Search the audit log of tool calls made on this host by any MCP client, in this or " +
			"earlier sessions: when, which tool, arguments, success, duration and client. Use it to see " +
			"what was already done or changed here before acting. id shows one call in full with its output.",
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
	q := AuditQuery{ID: in.ID, Tool: in.Tool, Host: in.Host, Failed: in.Failed, Contains: in.Contains, Limit: in.Limit}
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
		q.Limit = min(q.Limit, 1000)
	}
	recs, err := r.cfg.Audit.Query(ctx, q)
	if err != nil {
		return "", fmt.Errorf("querying the audit log: %w", err)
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
	return FormatRecords(recs) + fmt.Sprintf("\n[%d calls, newest first; audit_log with id shows one in full]", len(recs)), nil
}

// FormatRecords renders records as a table, one line each.
func FormatRecords(recs []CallRecord) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTIME (UTC)\tHOST\tTOOL\tRESULT\tTOOK\tCLIENT\tARGUMENTS")
	for _, c := range recs {
		res := "ok"
		if !c.OK {
			res = "FAILED"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Started.UTC().Format("2006-01-02 15:04:05"), c.Host, c.Tool, res,
			c.Duration.Round(time.Millisecond), orDash(c.Client), clipLine(strings.ReplaceAll(c.Args, "\n", `\n`), 120))
	}
	tw.Flush()
	return strings.TrimRight(b.String(), "\n")
}

// FormatRecord renders one record in full.
func FormatRecord(c CallRecord) string {
	var b strings.Builder
	field := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%-10s %s\n", k+":", v)
		}
	}
	field("id", strconv.FormatInt(c.ID, 10))
	field("time", c.Started.UTC().Format(time.RFC3339)+" ("+ago(c.Started)+")")
	field("host", c.Host)
	field("tool", c.Tool)
	field("result", map[bool]string{true: "ok", false: "FAILED"}[c.OK])
	field("took", c.Duration.Round(time.Millisecond).String())
	field("client", c.Client)
	field("remote", c.Remote)
	field("transport", c.Transport)
	field("session", c.Session)
	field("arguments", c.Args)
	field("error", c.Error)
	if c.Output != "" {
		b.WriteString("output:\n" + c.Output)
	}
	return strings.TrimRight(b.String(), "\n")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
