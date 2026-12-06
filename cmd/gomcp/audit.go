package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

// defaultDataDir is $XDG_STATE_HOME/gomcp, ~/.local/state/gomcp, or
// %LocalAppData%\gomcp on Windows.
func defaultDataDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "gomcp")
	}
	if runtime.GOOS == "windows" {
		if d, err := os.UserCacheDir(); err == nil {
			return filepath.Join(d, "gomcp")
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".local", "state", "gomcp")
	}
	return filepath.Join(os.TempDir(), "gomcp")
}

// sshClient is the client address of an SSH session (stdio over SSH).
func sshClient() string {
	if f := strings.Fields(os.Getenv("SSH_CONNECTION")); len(f) >= 2 {
		return f[0] + ":" + f[1]
	}
	return ""
}

// auditOff reports whether --audit-db turns the audit log off.
func (s state) auditOff() bool {
	return s.auditDB == "off" || s.auditDB == "none" || s.auditDB == ""
}

// openAudit opens the audit database the flags select, or returns nil for
// --audit-db off.
func openAudit(ctx context.Context, s state, maxOutput int) (*audit.Store, error) {
	if s.auditOff() {
		return nil, nil
	}
	dsn := s.auditDSN
	if s.auditDSNFile != "" {
		if dsn != "" {
			return nil, errors.New("set --audit-dsn or --audit-dsn-file, not both")
		}
		b, err := os.ReadFile(s.auditDSNFile)
		if err != nil {
			return nil, fmt.Errorf("reading the audit DSN: %w", err)
		}
		dsn = strings.TrimSpace(string(b))
	}
	if dsn == "" && s.auditDB == "sqlite" {
		dsn = filepath.Join(s.dataDir, "audit.db")
	}
	st, err := audit.Open(ctx, audit.Options{Driver: s.auditDB, DSN: dsn, MaxOutput: maxOutput, MaxArgs: 256 << 10})
	if err != nil {
		return nil, fmt.Errorf("%w (--audit-db off disables the audit log)", err)
	}
	return st, nil
}

// startRetention deletes old records now and every six hours.
func startRetention(ctx context.Context, st *audit.Store, retain string, log *slog.Logger) error {
	if retain == "" || retain == "0" {
		return nil
	}
	age, err := tools.ParseSince(retain)
	if err != nil || age <= 0 {
		return fmt.Errorf("--audit-retention %q: use a duration such as 90d or 720h", retain)
	}
	prune := func() {
		n, err := st.Prune(ctx, age)
		if err != nil && ctx.Err() == nil {
			log.Warn("audit: pruning old records failed", "error", err)
		} else if n > 0 {
			log.Info("audit: pruned old records", "deleted", n, "older_than", retain)
		}
	}
	prune()
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				prune()
			}
		}
	}()
	return nil
}

// listOnlyAudit marks audit_log as enabled in `gomcp tools`.
type listOnlyAudit struct{}

func (listOnlyAudit) Record(context.Context, tools.CallRecord) error { return nil }
func (listOnlyAudit) Query(context.Context, tools.AuditQuery) ([]tools.CallRecord, error) {
	return nil, nil
}

// cmdAudit searches the audit log from the command line.
func cmdAudit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var (
		s                       state
		tool, since, grep, host string
		failed                  bool
		limit                   int
		id                      int64
	)
	fs := flag.NewFlagSet("gomcp audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStateFlags(fs, &s)
	fs.StringVar(&tool, "tool", "", "only calls of this tool")
	fs.StringVar(&since, "since", "24h", "only calls this recent: 30m, 24h, 7d")
	fs.StringVar(&grep, "grep", "", "only calls whose arguments, output or error contain this text")
	fs.StringVar(&host, "host", "", "only calls on this host")
	fs.BoolVar(&failed, "failed", false, "only failed calls")
	fs.IntVar(&limit, "limit", 50, "most calls to list")
	fs.Int64Var(&id, "id", 0, "show one call in full")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if err := pickSecret(fs, "audit-dsn", &s.auditDSN, &s.auditDSNFile, ""); err != nil {
		return err
	}
	if s.auditOff() {
		return errors.New("the audit log is off (--audit-db)")
	}
	if s.auditDB == "sqlite" && s.auditDSN == "" && s.auditDSNFile == "" {
		if _, err := os.Stat(filepath.Join(s.dataDir, "audit.db")); err != nil {
			return fmt.Errorf("no audit database at %s (set --data-dir or --audit-dsn)", filepath.Join(s.dataDir, "audit.db"))
		}
	}
	st, err := openAudit(ctx, s, -1)
	if err != nil {
		return err
	}
	defer st.Close()

	q := tools.AuditQuery{ID: id, Tool: tool, Host: host, Failed: failed, Contains: grep, Limit: limit}
	if id == 0 {
		d, err := tools.ParseSince(since)
		if err != nil {
			return err
		}
		q.Since = time.Now().Add(-d)
	}
	recs, err := st.Query(ctx, q)
	if err != nil {
		return err
	}
	switch {
	case id != 0 && len(recs) == 0:
		return fmt.Errorf("no audit record %d", id)
	case id != 0:
		fmt.Fprintln(stdout, tools.FormatRecord(recs[0]))
	case len(recs) == 0:
		fmt.Fprintf(stdout, "no tool calls in the last %s matching the filters\n", since)
	default:
		fmt.Fprintln(stdout, tools.FormatRecords(recs))
	}
	return nil
}
