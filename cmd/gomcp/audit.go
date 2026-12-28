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
// %LocalAppData%\gomcp on Windows. Without $HOME the home directory comes
// from the user database. With no home directory at all it is "", and
// serve and audit ask for --data-dir: a shared fallback such as
// /tmp/gomcp could be created first by another user.
func defaultDataDir() string {
	// XDG says to ignore a relative path.
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "gomcp")
	}
	if runtime.GOOS == "windows" {
		if d, err := os.UserCacheDir(); err == nil {
			return filepath.Join(d, "gomcp")
		}
	}
	h, err := os.UserHomeDir()
	if err != nil {
		if u, uerr := currentUser(); uerr == nil {
			h = u.HomeDir
		}
	}
	if h == "" {
		return ""
	}
	return filepath.Join(h, ".local", "state", "gomcp")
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

// resolveAuditFile snapshots the credential used for this connection. A
// running worker must identify its actual database even after a file rotates.
func (s state) resolveAuditFile() (state, error) {
	if s.auditOff() || s.auditDSNFile == "" {
		return s, nil
	}
	if s.auditDSN != "" {
		return s, errors.New("set --audit-dsn or --audit-dsn-file, not both")
	}
	b, err := os.ReadFile(s.auditDSNFile)
	if err != nil {
		return s, fmt.Errorf("reading the audit DSN: %w", err)
	}
	s.auditDSN, s.auditDSNFile = strings.TrimSpace(string(b)), ""
	return s, nil
}

// openAudit opens the audit database the flags select, or returns nil for
// --audit-db off.
func openAudit(ctx context.Context, s state, maxOutput int, log *slog.Logger) (*audit.Store, error) {
	if s.auditOff() {
		return nil, nil
	}
	s, err := s.resolveAuditFile()
	if err != nil {
		return nil, err
	}
	dsn := s.auditDSN
	if dsn == "" && s.auditDB == "sqlite" {
		if s.dataDir == "" { // never ./audit.db
			return nil, errors.New("no data directory for the audit database: set --data-dir or --audit-dsn")
		}
		// A data directory is always a path, even if its first component
		// looks like a PostgreSQL setting (for example, host=local).
		dsn, err = filepath.Abs(filepath.Join(s.dataDir, "audit.db"))
		if err != nil {
			return nil, fmt.Errorf("resolving the default audit database path: %w", err)
		}
	}
	st, err := audit.Open(ctx, audit.Options{Driver: s.auditDB, DataDir: s.dataDir, DSN: dsn, MaxOutput: maxOutput, MaxArgs: 256 << 10, NoMigrate: !s.auditMigrate, Logger: log})
	if err != nil {
		hint := "--audit-db off disables the audit log"
		if s.auditDB == "sqlite" {
			hint = "--audit-dsn picks another file; " + hint
		}
		return nil, fmt.Errorf("%w (%s)", err, hint)
	}
	return st, nil
}

func parseRetention(retain string) (time.Duration, error) {
	retain = strings.TrimSpace(retain)
	if retain == "" || retain == "0" || retain == "none" {
		return 0, nil
	}
	age, err := tools.ParseSince(retain)
	if err != nil || age <= 0 {
		return 0, fmt.Errorf("--audit-retention %q: use a duration such as 90d or 720h, or 0 or none to keep all", retain)
	}
	return age, nil
}

// startRetention prunes this host's old records now and every six hours.
func startRetention(ctx context.Context, st *audit.Store, age time.Duration, log *slog.Logger) {
	if age == 0 {
		return
	}
	prune := func() {
		n, err := st.Prune(ctx, age)
		if err != nil && ctx.Err() == nil {
			log.Warn("audit: pruning old records failed", "error", err)
		} else if n > 0 {
			attrs := []any{"deleted", n, "older_than", age.String()}
			if st.Shared() {
				attrs = append(attrs, "host", st.Host())
			}
			log.Info("audit: pruned old records", attrs...)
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
}

// listOnlyAudit marks audit_log as enabled in `gomcp tools`.
type listOnlyAudit struct{}

func (listOnlyAudit) Record(context.Context, tools.CallRecord) error { return nil }
func (listOnlyAudit) Query(context.Context, tools.AuditQuery) ([]tools.CallRecord, error) {
	return nil, nil
}

// cmdAudit searches the audit log from the command line, every host's
// calls unless --host picks one. `gomcp audit migrate` migrates it.
func cmdAudit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "migrate" {
		return cmdAuditMigrate(ctx, args[1:], stdout, stderr)
	}
	var (
		s                       state
		tool, since, grep, host string
		session                 string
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
	fs.StringVar(&host, "host", "", "only calls on this host (default: every host)")
	fs.StringVar(&session, "session", "", "only calls made in this gomcp session (stateful mode)")
	fs.BoolVar(&failed, "failed", false, "only calls that failed or did not finish")
	fs.IntVar(&limit, "limit", 50, "most calls to list")
	fs.Int64Var(&id, "id", 0, "show one call in full")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gomcp audit: unexpected argument %q (the migrate command comes first: gomcp audit migrate [flags])\n", fs.Arg(0))
		return errUsage
	}
	if err := s.checkEnv(fs); err != nil {
		return err
	}
	if err := pickSecret(fs, "audit-dsn", &s.auditDSN, &s.auditDSNFile, ""); err != nil {
		return err
	}
	if s.auditOff() {
		return errors.New("the audit log is off (--audit-db)")
	}
	d, err := tools.ParseSince(since)
	if err != nil {
		return err
	}
	if s.defaultAuditDB() {
		if err := s.checkDataDir(fs); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(s.dataDir, "audit.db")); err != nil {
			return fmt.Errorf("no audit database at %s (set --data-dir or --audit-dsn)", filepath.Join(s.dataDir, "audit.db"))
		}
	}
	st, err := openAudit(ctx, s, -1, nil)
	if err != nil {
		return err
	}
	defer st.Close()

	q := tools.AuditQuery{ID: id, Tool: tool, Host: host, AgentSession: session, Failed: failed, Contains: grep, Limit: limit}
	if id == 0 {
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

// cmdAuditMigrate creates or upgrades the audit schema. With PostgreSQL it
// runs with the role that owns the schema, so hosts can run with
// --audit-migrate=false and a role that may not change it.
func cmdAuditMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var s state
	fs := flag.NewFlagSet("gomcp audit migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStateFlags(fs, &s)
	// This command refuses false (below), so its help says so.
	fs.Lookup("audit-migrate").Usage = "must stay true: audit migrate always migrates; run gomcp audit --audit-migrate=false to only check the schema (GOMCP_AUDIT_MIGRATE)"
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gomcp audit migrate: unexpected argument %q\n", fs.Arg(0))
		return errUsage
	}
	if err := s.checkEnv(fs); err != nil {
		return err
	}
	if err := pickSecret(fs, "audit-dsn", &s.auditDSN, &s.auditDSNFile, ""); err != nil {
		return err
	}
	if s.auditOff() {
		return errors.New("the audit log is off (--audit-db)")
	}
	if !s.auditMigrate {
		what := "GOMCP_AUDIT_MIGRATE=" + strings.TrimSpace(os.Getenv("GOMCP_AUDIT_MIGRATE"))
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "audit-migrate" {
				what = "--audit-migrate=false"
			}
		})
		return fmt.Errorf("gomcp audit migrate always migrates, and %s says not to: leave it out to migrate, or run gomcp audit --audit-migrate=false to only check the schema", what)
	}
	st, err := openAudit(ctx, s, -1, nil)
	if err != nil {
		return err
	}
	defer st.Close()
	applied, version, err := st.Migrated(ctx)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Fprintf(stdout, "the audit schema is up to date (version %d)\n", version)
		return nil
	}
	fmt.Fprintf(stdout, "applied %d migration(s); the audit schema is at version %d\n", len(applied), version)
	return nil
}
