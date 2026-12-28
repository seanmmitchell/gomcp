// Command gomcp is a small, self-contained MCP server that gives a model a
// shell, file tools and read-only views of the host it runs on.
//
// Usage:
//
//	gomcp [serve] [flags]   serve MCP on stdio (default) or HTTP (--http)
//	gomcp tools [flags]     list the tools and whether the flags enable them
//	gomcp token             print a random bearer token
//	gomcp version           print the version
//
// Serve flags override their environment variables. Run `gomcp serve -h`
// for the list, including JOB_HANDOFF.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/serve"
	"github.com/seanmmitchell/gomcp/internal/tools"
	"github.com/seanmmitchell/gomcp/internal/version"
)

func main() {
	// catchSignals also keeps SIGPIPE from killing gomcp, so a write to a
	// stdout or stderr the client has closed fails with EPIPE instead.
	ctx, stop := signal.NotifyContext(context.Background(), catchSignals()...)
	go func() {
		// After the first signal restore the default behaviour, so a second
		// Ctrl-C or TERM terminates immediately instead of waiting for
		// shutdown (a second hangup is ignored).
		<-ctx.Done()
		stop()
	}()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// errUsage marks command line errors (exit code 2); the message has been
// printed already.
var errUsage = errors.New("usage error")

// run executes the command line args and returns the process exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cmd, rest := "serve", args
	if len(args) > 0 && (len(args[0]) == 0 || args[0][0] != '-') {
		cmd, rest = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve", "server":
		err = cmdServe(ctx, rest, stderr)
	case "call-service":
		err = cmdServer(ctx, rest, stderr, true)
	case "call-worker":
		err = runCallWorker(ctx, os.Stdin, stdout)
	case "tool-job":
		err = tools.RunToolJob(ctx, os.Stdin, stdout)
	case "tools":
		err = cmdTools(rest, stdout, stderr)
	case "audit":
		err = cmdAudit(ctx, rest, stdout, stderr)
	case "token":
		err = cmdToken(stdout)
	case "version":
		fmt.Fprintln(stdout, version.String())
	case "help", "-h", "--help":
		usage(stdout)
	default:
		fmt.Fprintf(stderr, "gomcp: unknown command %q\n\n", cmd)
		usage(stderr)
		return 2
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	}
	fmt.Fprintln(stderr, "gomcp:", err)
	return 1
}

func usage(w io.Writer) {
	fmt.Fprint(w, `gomcp: an MCP server with a shell, file tools and host views

Usage:
  gomcp [serve] [flags]   serve MCP on stdio (default) or HTTP (--http)
  gomcp tools [flags]     list the tools and whether the flags enable them
  gomcp audit [flags]     search the audit log of tool calls
  gomcp audit migrate     create or upgrade the audit schema (as its owner)
  gomcp token             print a random bearer token for --token-file
  gomcp version           print the version

Run "gomcp serve -h" for the serve flags and their environment variables.
`)
}

// options are the serve flags.
type options struct {
	http, token, tokenFile, allowedHosts, tlsCert, tlsKey      string
	name, instructions, instructionsFile, instructionsExtra    string
	shell, disable, logLevel, waitTargets, waitAlias, waitMode string
	mode, workspaceDir                                         string
	readOnly, sudo                                             bool
	backgroundOnTimeout                                        bool
	auditRequired, auditAllHosts, auditLogDetails              bool
	maxOutput                                                  int
	httpReadTimeout                                            time.Duration
	httpMaxConnections, httpMaxConnectionsPerSession           int
	defaultTimeout, maxTimeout                                 time.Duration
	jobHandoff                                                 time.Duration
	waitTimeout, waitMaxTimeout                                time.Duration
	jobTimeout, jobMaxTimeout                                  time.Duration
	sessionIdle                                                time.Duration
	state
	// waitWarns are the wait_for warnings from takeWaitTargets, logged by
	// the command that ran it.
	waitWarns []string
}

// noLimit is how a duration flag that accepts "none" stores it; tools.Config
// reads a negative job timeout as no limit.
const noLimit time.Duration = -1

// durationFlag is a duration flag that also takes days (7d) and, if none
// is set, "none" or 0 for no limit.
type durationFlag struct {
	p       *time.Duration
	none    bool
	handoff bool
}

func (f durationFlag) String() string {
	switch {
	case f.p == nil:
		return ""
	case *f.p < 0 && f.none:
		return "none"
	}
	return tools.FormatDuration(*f.p)
}

func (f durationFlag) Set(s string) error {
	s = strings.TrimSpace(s)
	if f.none && (s == "none" || s == "0") {
		*f.p = noLimit
		return nil
	}
	d, err := tools.ParseSince(s)
	if err != nil {
		return err
	}
	if f.handoff {
		// Zero disables early handoff. A shorter positive wait is a
		// configuration mistake, so keep the normal foreground window.
		switch {
		case d == 0:
			d = noLimit
		case d < 5*time.Second:
			d = tools.DefaultJobHandoff
		}
	} else if d == 0 {
		if f.none {
			return fmt.Errorf("bad duration %q: use e.g. 30m, 24h or 7d, or none", s)
		}
		return fmt.Errorf("bad duration %q: must be more than 0", s)
	}
	*f.p = d
	return nil
}

// positiveIntFlag accepts a decimal connection limit.
type positiveIntFlag int

func (f *positiveIntFlag) Set(s string) error {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return fmt.Errorf("want a positive integer, got %q", s)
	}
	*f = positiveIntFlag(n)
	return nil
}

func (f *positiveIntFlag) String() string { return strconv.Itoa(int(*f)) }

// checkEnv reports invalid environment values unless a command-line flag overrides them.
func (s *state) checkEnv(fs *flag.FlagSet) error {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, f := range slices.Sorted(maps.Keys(s.envErrs)) {
		if !set[f] {
			return s.envErrs[f]
		}
	}
	return nil
}

// envWarnings reports ignored settings and malformed booleans whose
// flags were not given on the command line.
func (s *state) envWarnings(fs *flag.FlagSet) []string {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var out []string
	// Older gomcp.env headers said every serve flag used the prefix.
	// This spelling is always ignored, even with an explicit override.
	if _, present := os.LookupEnv("GOMCP_JOB_HANDOFF"); present {
		out = append(out, "ignoring GOMCP_JOB_HANDOFF (use JOB_HANDOFF or --job-handoff)")
	}
	for _, f := range slices.Sorted(maps.Keys(s.envWarns)) {
		if !set[f] {
			out = append(out, s.envWarns[f])
		}
	}
	return out
}

// state are the flags for the data directory and the audit database,
// shared by serve and audit.
type state struct {
	dataDir, tmuxSocket, jobBackend              string
	auditDB, auditDSN, auditDSNFile, auditRetain string
	auditOutput                                  int
	auditMigrate                                 bool
	// envErrs are invalid environment values, by flag name:
	// an error unless the flag is given on the command line (see checkEnv).
	// envWarns are bad booleans that are only warned about (envWarnings).
	envErrs  map[string]error
	envWarns map[string]string
}

// addStateFlags declares the data directory and audit database flags.
func addStateFlags(fs *flag.FlagSet, s *state) {
	s.envErrs = map[string]error{}
	s.envWarns = map[string]string{}
	str := func(p *string, flagName, env, def, help string) {
		fs.StringVar(p, flagName, envOr(env, def), help+" ("+env+")")
	}
	str(&s.dataDir, "data-dir", "GOMCP_DATA_DIR", defaultDataDir(), "directory for background jobs and the SQLite audit database")
	str(&s.auditDB, "audit-db", "GOMCP_AUDIT_DB", "sqlite", "audit database: sqlite, postgres or off")
	str(&s.auditDSN, "audit-dsn", "GOMCP_AUDIT_DSN", "", "SQLite file (default <data-dir>/audit.db) or PostgreSQL URL; prefer --audit-dsn-file for passwords")
	fs.Lookup("audit-dsn").DefValue = "" // Keep the environment value out of usage text.
	str(&s.auditDSNFile, "audit-dsn-file", "GOMCP_AUDIT_DSN_FILE", "", "file holding the audit DSN")
	// false protects the schema, so another value is an error (checkEnv):
	// a typo must not migrate with a role meant only to use it.
	migrate, err := envBoolOr("GOMCP_AUDIT_MIGRATE", true)
	if err != nil {
		s.envErrs["audit-migrate"] = err
	}
	fs.BoolVar(&s.auditMigrate, "audit-migrate", migrate, "create and upgrade the audit schema on start; false only checks it, for a database role that may not change it (GOMCP_AUDIT_MIGRATE)")
}

// flagSet declares the serve flags with defaults from the environment.
func flagSet(name string, o *options, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("gomcp "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	str := func(p *string, flagName, env, def, help string) {
		fs.StringVar(p, flagName, envOr(env, def), help+" ("+env+")")
	}
	str(&o.http, "http", "GOMCP_HTTP", "", "serve streamable HTTP on this address, e.g. 10.0.0.5:8765 (default: stdio)")
	str(&o.token, "token", "GOMCP_TOKEN", "", "bearer token HTTP clients must send; prefer --token-file")
	fs.Lookup("token").DefValue = "" // Keep the environment value out of usage text.
	str(&o.tokenFile, "token-file", "GOMCP_TOKEN_FILE", "", "file holding the bearer token")
	str(&o.allowedHosts, "allowed-hosts", "GOMCP_ALLOWED_HOSTS", "", "comma-separated HTTP Host and MCP Origin names (default: listener, machine and loopback names)")
	str(&o.tlsCert, "tls-cert", "GOMCP_TLS_CERT", "", "TLS certificate file: serve HTTPS")
	str(&o.tlsKey, "tls-key", "GOMCP_TLS_KEY", "", "TLS private key file")
	str(&o.name, "name", "GOMCP_NAME", "gomcp", "server name reported to clients")
	str(&o.instructions, "instructions", "GOMCP_INSTRUCTIONS", "", "instructions sent to clients, replacing the generated host description")
	str(&o.instructionsFile, "instructions-file", "GOMCP_INSTRUCTIONS_FILE", "", "read the instructions from this file")
	str(&o.instructionsExtra, "instructions-extra", "GOMCP_INSTRUCTIONS_EXTRA", "", "text appended to the instructions, e.g. site notes")
	str(&o.shell, "shell", "GOMCP_SHELL", "", `command the bash tool runs commands with (default "bash -lc", else "sh -c")`)
	str(&o.disable, "disable", "GOMCP_DISABLE", "", "comma-separated tools to turn off")
	str(&o.mode, "mode", "GOMCP_MODE", tools.ModeStateless, "stateless: every call stands alone; stateful: agents open a session with session_start and pass its id to every tool, and the session keeps a workspace, the working directory and exported variables")
	str(&o.workspaceDir, "workspace-dir", "GOMCP_WORKSPACE_DIR", "", "stateful mode: directory each session's workspace is created in, <dir>/<session id> (default ~/gomcp-workspaces)")
	str(&o.waitMode, "wait-mode", "GOMCP_WAIT_MODE", string(tools.WaitModeLocal), "where wait_for port and url may connect: local (this host only), allow (this host and --wait-targets), block (any host but --wait-targets) or open (any host)")
	str(&o.waitTargets, "wait-targets", "GOMCP_WAIT_TARGETS", "", "comma-separated destinations wait_for port and url may reach (allow) or not reach (block): IP addresses, CIDRs, host names, or * for any (allow only)")
	str(&o.waitAlias, "wait-hosts", "GOMCP_WAIT_HOSTS", "", "deprecated alias used when neither --wait-targets nor GOMCP_WAIT_TARGETS is set")
	str(&o.logLevel, "log-level", "GOMCP_LOG_LEVEL", "info", "debug, info, warn or error (logs go to stderr)")
	str(&o.tmuxSocket, "tmux-socket", "GOMCP_TMUX_SOCKET", "gomcp", "tmux server name (tmux -L) background jobs run on")
	str(&o.jobBackend, "job-backend", "GOMCP_JOB_BACKEND", "auto", "background jobs run in tmux (attachable, interactive), as plain processes (pipe), or auto: tmux when installed")
	str(&o.auditRetain, "audit-retention", "GOMCP_AUDIT_RETENTION", "", "delete audit records older than this, e.g. 90d (default: keep all)")
	addStateFlags(fs, &o.state)
	fs.IntVar(&o.auditOutput, "audit-output", o.envInt("audit-output", "GOMCP_AUDIT_OUTPUT", 65536), "most bytes of each call's output to keep in the audit log; 0 keeps none (GOMCP_AUDIT_OUTPUT)")
	// A GOMCP_* boolean that is neither true nor false (systemd keeps a
	// comment after a value as part of it) is an error (checkEnv) when the
	// flag turns on a protection: a typo must not leave --read-only or
	// --audit-required off. When the flag grants more, the value is read as
	// false, as gomcp always did, with a warning (envWarnings): false is the
	// safe reading, and a gomcp.env kept by an upgrade keeps working.
	boolean := func(p *bool, flagName, env string, protects bool, help string) {
		v, err := envBool(env)
		if err != nil {
			if protects {
				o.envErrs[flagName] = err
			} else {
				o.envWarns[flagName] = fmt.Sprintf("%s=%q is neither true nor false: read as false (use true or false, with no comment after it)", env, strings.TrimSpace(os.Getenv(env)))
			}
		}
		fs.BoolVar(p, flagName, v, help+" ("+env+")")
	}
	boolean(&o.readOnly, "read-only", "GOMCP_READ_ONLY", true, "turn off bash, the job tools, write_file and edit_file")
	boolean(&o.sudo, "sudo", "GOMCP_SUDO", false, "run journalctl, systemctl and ss through sudo -n for a full view")
	boolean(&o.auditRequired, "audit-required", "GOMCP_AUDIT_REQUIRED", true, "refuse every tool call but audit_log (which only reads the log) whose start cannot be recorded in the audit log, instead of running it unrecorded")
	boolean(&o.auditAllHosts, "audit-log-all-hosts", "GOMCP_AUDIT_LOG_ALL_HOSTS", false, "let audit_log show the calls of every host sharing the audit database, not only this host's")
	boolean(&o.auditLogDetails, "audit-log-details", "GOMCP_AUDIT_LOG_DETAILS", false, "let audit_log show the output, errors and arguments of every call on a server without bash (--read-only), which withholds them by default, and let its file tools open the data directory and audit database")
	fs.IntVar(&o.maxOutput, "max-output", o.envInt("max-output", "GOMCP_MAX_OUTPUT", 100_000), "most bytes of text a tool call returns (GOMCP_MAX_OUTPUT)")
	// Keep the default on a bad environment value so an explicit flag can override it.
	envFlag := func(f flag.Value, flagName, env, help string) {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			if err := f.Set(v); err != nil {
				o.envErrs[flagName] = fmt.Errorf("%s: %w", env, err)
			}
		}
		fs.Var(f, flagName, help+" ("+env+")")
	}
	positiveInt := func(p *int, flagName, env string, def int, help string) {
		*p = def
		envFlag((*positiveIntFlag)(p), flagName, env, help)
	}
	positiveInt(&o.httpMaxConnections, "http-max-connections", "GOMCP_HTTP_MAX_CONNECTIONS", serve.DefaultHTTPMaxConnections, "maximum simultaneous TCP connections to the HTTP listener")
	positiveInt(&o.httpMaxConnectionsPerSession, "http-max-connections-per-session", "GOMCP_HTTP_MAX_CONNECTIONS_PER_SESSION", serve.DefaultHTTPMaxConnectionsPerSession, "maximum concurrent HTTP tool calls per gomcp session in stateful mode; excess calls receive HTTP 429")
	// Durations take days too (7d).
	dur := func(p *time.Duration, flagName, env string, def time.Duration, none bool, help string) {
		*p = def
		envFlag(durationFlag{p: p, none: none, handoff: flagName == "job-handoff"}, flagName, env, help)
	}
	dur(&o.httpReadTimeout, "http-read-timeout", "GOMCP_HTTP_READ_TIMEOUT", serve.DefaultHTTPReadTimeout, false, "time allowed to read an entire HTTP request, including its body")
	dur(&o.defaultTimeout, "timeout", "GOMCP_TIMEOUT", 15*time.Minute, false, "default bash timeout")
	dur(&o.jobHandoff, "job-handoff", "JOB_HANDOFF", tools.DefaultJobHandoff, true, "return a job ID after this much foreground Bash execution without extending the deadline (0, 0s or none disables early handoff, positive waits below 5s use 15s)")
	boolean(&o.backgroundOnTimeout, "background-on-timeout", "GOMCP_BACKGROUND_ON_TIMEOUT", false, "by default continue eligible foreground Bash and native tool calls as jobs when their timeout expires")
	dur(&o.maxTimeout, "max-timeout", "GOMCP_MAX_TIMEOUT", 24*time.Hour, false, "longest bash timeout a call may ask for")
	dur(&o.waitTimeout, "wait-timeout", "GOMCP_WAIT_TIMEOUT", time.Minute, false, "default wait_for timeout")
	dur(&o.waitMaxTimeout, "wait-max-timeout", "GOMCP_WAIT_MAX_TIMEOUT", 2*time.Hour, false, "longest wait_for timeout a call may ask for")
	dur(&o.jobTimeout, "job-timeout", "GOMCP_JOB_TIMEOUT", 7*24*time.Hour, true, "time limit of a background job whose call sets no timeout; none: no limit")
	dur(&o.jobMaxTimeout, "job-max-timeout", "GOMCP_JOB_MAX_TIMEOUT", noLimit, true, "longest time limit a background job may ask for; none lets a job ask for no limit (timeout -1)")
	dur(&o.sessionIdle, "session-idle", "GOMCP_SESSION_IDLE", 7*24*time.Hour, true, "stateful mode: close a session unused for this long (deleting its saved variables) and forget one closed this long ago; none: never. A session keeps the limit of the server that started it")
	return fs
}

func (o *options) toolsConfig(log *slog.Logger) tools.Config {
	return tools.Config{
		MaxOutput:           o.maxOutput,
		DefaultTimeout:      o.defaultTimeout,
		JobHandoff:          o.jobHandoff,
		BackgroundOnTimeout: o.backgroundOnTimeout,
		MaxTimeout:          o.maxTimeout,
		WaitTimeout:         o.waitTimeout,
		WaitMaxTimeout:      o.waitMaxTimeout,
		JobTimeout:          o.jobTimeout,
		JobMaxTimeout:       o.jobMaxTimeout,
		Shell:               strings.Fields(o.shell),
		ReadOnly:            o.readOnly,
		Disabled:            splitList(o.disable),
		Sudo:                o.sudo,
		DataDir:             o.dataDir,
		TmuxSocket:          o.tmuxSocket,
		JobBackend:          o.jobBackend,
		Logger:              log,
		WaitMode:            tools.WaitMode(o.waitMode),
		WaitTargets:         splitList(o.waitTargets),
		Mode:                strings.TrimSpace(o.mode),
		WorkspaceDir:        o.workspaceDir,
		SessionIdle:         o.sessionIdle,

		AuditRequired:   o.auditRequired,
		AuditAllHosts:   o.auditAllHosts,
		AuditLogDetails: o.auditLogDetails,
	}
}

// setFlags are the flag names given on the command line, which outrank both
// their environment variables and the deprecated aliases.
type setFlags map[string]bool

func givenFlags(fs *flag.FlagSet) setFlags {
	set := setFlags{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// takeWaitTargets settles where wait_for may connect and returns warnings.
// It writes the canonical mode and the targets to o.waitMode and
// o.waitTargets, so call it before toolsConfig.
//
//   - --wait-hosts (GOMCP_WAIT_HOSTS) is a deprecated alias of
//     --wait-targets, still honoured while saying so.
//   - A legacy list alone selects allow: with the new local default it would
//     otherwise be parsed and ignored, and the warning would claim a setting
//     that no longer works. An explicit mode stays authoritative.
//   - A given flag outranks its variable even when empty, so an operator can
//     clear an inherited list.
//   - The mode is stored canonically (LOCAL as local). The worker handshake
//     fingerprints the configuration, so a server and its execution service
//     spelling it differently would reject every call.
func (o *options) takeWaitTargets(set setFlags) []string {
	const dep = "--wait-hosts (GOMCP_WAIT_HOSTS) is now --wait-targets (GOMCP_WAIT_TARGETS)"
	var warns []string

	// flagSet applies environment defaults before parsing flags. An explicitly
	// empty new setting still takes precedence over the deprecated alias.
	targets := strings.TrimSpace(o.waitTargets)
	alias := strings.TrimSpace(o.waitAlias)
	mode := strings.TrimSpace(o.waitMode)
	_, targetsEnvSet := os.LookupEnv("GOMCP_WAIT_TARGETS")
	_, modeEnvSet := os.LookupEnv("GOMCP_WAIT_MODE")

	switch {
	case alias == "":
	case set["wait-targets"] || targetsEnvSet:
		warns = append(warns, dep+"; both are set, so --wait-targets wins")
	default:
		targets = alias
		warns = append(warns, dep+"; it still works, but the name is deprecated")
		// The mode the operator did not choose follows the legacy list.
		if !set["wait-mode"] && !modeEnvSet {
			mode = string(tools.WaitModeAllow)
			warns = append(warns, "the deprecated name reaches its destinations with --wait-mode allow")
		}
	}

	m, err := tools.CanonicalWaitMode(tools.WaitMode(mode))
	if err != nil {
		// CheckWaitRules reports it with the rest; keep it as written.
		m = tools.WaitMode(mode)
	}
	o.waitMode, o.waitTargets = string(m), targets
	return warns
}

func cmdServe(ctx context.Context, args []string, stderr io.Writer) error {
	return cmdServer(ctx, args, stderr, false)
}

func cmdServer(ctx context.Context, args []string, stderr io.Writer, workerService bool) error {
	var o options
	fs := flagSet("serve", &o, stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gomcp serve: unexpected argument %q\n", fs.Arg(0))
		return errUsage
	}
	if err := o.checkEnv(fs); err != nil {
		return err
	}
	retention, retentionErr := parseRetention(o.auditRetain)
	if retentionErr != nil {
		return retentionErr
	}
	for _, w := range o.takeWaitTargets(givenFlags(fs)) {
		o.waitWarns = append(o.waitWarns, w)
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(o.logLevel)); err != nil {
		return fmt.Errorf("--log-level: %w", err)
	}
	// Logs go to stderr: on stdio, stdout carries the protocol.
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	for _, w := range o.envWarnings(fs) {
		log.Warn(w)
	}
	for _, w := range o.waitWarns {
		log.Warn(w)
	}

	// systemd's LoadCredential (247+) hands the root-only token and DSN
	// files to the service in $CREDENTIALS_DIRECTORY.
	if err := pickSecret(fs, "audit-dsn", &o.auditDSN, &o.auditDSNFile, "audit-dsn"); err != nil {
		return err
	}
	var token string
	var err error
	if !workerService {
		if err := pickSecret(fs, "token", &o.token, &o.tokenFile, "token"); err != nil {
			return err
		}
		token, err = readToken(o.token, o.tokenFile)
		if err != nil {
			return err
		}
		if o.http == "" && (token != "" || o.tlsCert != "" || o.tlsKey != "" || o.allowedHosts != "") {
			log.Warn("--token, --tls-cert, --tls-key and --allowed-hosts only apply with --http; serving stdio")
		}
		if o.http != "" && token == "" {
			return errors.New("--http needs a bearer token: set --token-file (create one with `gomcp token`) or GOMCP_TOKEN")
		}
	}
	cfg := o.toolsConfig(log)
	if err := tools.CheckWaitRules(cfg.WaitMode, cfg.WaitTargets); err != nil {
		return err
	}
	if w := waitTargetsUnused(cfg); w != "" {
		log.Warn(w)
	}
	if err := o.checkDataDir(fs); err != nil {
		return err
	}
	if err := prepareDataDir(o.dataDir, o.defaultAuditDB(), jobsEnabled(cfg)); err != nil {
		return err
	}
	if cfg.Mode == tools.ModeStateful {
		// A server without bash keeps no workspaces: its sessions only
		// group calls.
		if jobsEnabled(cfg) {
			cfg.WorkspaceDir = tools.WorkspaceDir(cfg)
			if cfg.WorkspaceDir == "" {
				return errors.New("stateful mode: there is no home directory for the sessions' workspaces; set --workspace-dir")
			}
		} else {
			cfg.WorkspaceDir = ""
		}
		if err := prepareSessions(o.dataDir, cfg.WorkspaceDir); err != nil {
			return err
		}
	}

	cfg.Transport, cfg.Remote = "stdio", sshClient()
	if o.http != "" {
		cfg.Transport, cfg.Remote = "http", ""
	}
	o.state, err = o.state.resolveAuditFile()
	if err != nil {
		return err
	}
	if o.state.auditDB == "sqlite" && o.auditDSN != "" {
		// Protect external SQLite state even before a worker can connect.
		file := o.auditDSN
		cfg.PrivatePaths = []string{file, file + "-wal", file + "-shm", file + "-journal"}
	}
	if o.auditOff() && o.auditRequired {
		return errors.New("--audit-required needs the audit log, which --audit-db turns off")
	}
	if workerService {
		if os.Getenv("GOMCP_CALL_SOCKET") == "auto" && callSocket(ctx, "auto", log) == "" {
			return errors.New("custom systemd settings require explicit configuration of both call units")
		}
		if o.auditOff() {
			return errors.New("call-service needs the audit database")
		}
		store := newWorkerAudit(o.state, o.auditOutput, log)
		defer store.close()
		cfg.Audit = store
		if _, err := tools.Register(nil, cfg); err != nil {
			return err
		}
		client := newCallClient(ctx, cfg, o.state, "", level)
		defer client.close()
		return runCallService(ctx, client.cfg)
	}
	store, err := openAudit(ctx, o.state, o.auditOutput, log)
	if err != nil {
		return err
	}
	if store != nil {
		defer store.Close()
		cfg.Audit = store
		startRetention(ctx, store, retention, log)
	}
	// Drain local handlers and transport waiters before closing their audit
	// connection. Accepted work has its own process and audit connection.
	calls := tools.NewCalls()
	cfg.Calls = calls
	// Handed-off pipes need an owner after the transport exits, even when
	// there is no audit store. Only audited calls use the shared service.
	if store != nil || jobsEnabled(cfg) {
		socket := ""
		if store != nil {
			socket = callSocket(ctx, os.Getenv("GOMCP_CALL_SOCKET"), log)
		}
		client := newCallClient(ctx, cfg, o.state, socket, level)
		defer client.close()
		cfg.Forward = client.run
	}
	defer context.AfterFunc(ctx, calls.Cancel)()
	defer func() {
		if !calls.Wait(15 * time.Second) {
			log.Warn("tool calls were still running at exit; they may be missing from the audit log")
		}
	}()

	instructions := o.instructions
	if o.instructionsFile != "" {
		b, err := os.ReadFile(o.instructionsFile)
		if err != nil {
			return err
		}
		instructions = string(b)
	}
	if instructions == "" {
		instructions = tools.Instructions(tools.ReadHost(ctx), cfg, o.instructionsExtra)
	} else if o.instructionsExtra != "" {
		instructions = strings.TrimSpace(instructions) + "\n\n" + strings.TrimSpace(o.instructionsExtra)
	}

	var sdkLog *slog.Logger
	if level <= slog.LevelDebug {
		sdkLog = log
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:       o.name,
		Title:      "gomcp",
		Version:    version.Short(),
		WebsiteURL: "https://github.com/seanmmitchell/gomcp",
	}, &mcp.ServerOptions{Instructions: instructions, Logger: sdkLog})
	names, err := tools.Register(srv, cfg)
	if err != nil {
		return err
	}
	go tools.WatchJobs(ctx, cfg)     // stops jobs past their time limit
	go tools.WatchSessions(ctx, cfg) // closes idle sessions (stateful mode)

	transport := "stdio"
	if o.http != "" {
		transport = "http"
	}
	log.Info("starting", "version", version.Short(), "transport", transport, "audit", o.auditDB, "data", o.dataDir, "tools", strings.Join(names, ","))
	if o.http == "" {
		return serve.Stdio(ctx, srv)
	}
	return serve.HTTP(ctx, srv, serve.HTTPOptions{
		Addr:                     o.http,
		Token:                    token,
		AllowedHosts:             splitList(o.allowedHosts),
		ReadTimeout:              o.httpReadTimeout,
		MaxConnections:           o.httpMaxConnections,
		MaxConnectionsPerSession: o.httpMaxConnectionsPerSession,
		Stateful:                 cfg.Mode == tools.ModeStateful,
		TLSCert:                  o.tlsCert,
		TLSKey:                   o.tlsKey,
		Logger:                   log,
	})
}

func cmdTools(args []string, stdout, stderr io.Writer) error {
	var o options
	fs := flagSet("tools", &o, stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gomcp tools: unexpected argument %q\n", fs.Arg(0))
		return errUsage
	}
	if err := o.checkEnv(fs); err != nil {
		return err
	}
	for _, w := range o.envWarnings(fs) {
		fmt.Fprintln(stderr, "gomcp: warning:", w)
	}
	o.waitWarns = o.takeWaitTargets(givenFlags(fs))
	for _, w := range o.waitWarns {
		fmt.Fprintln(stderr, "gomcp: warning:", w)
	}
	cfg := o.toolsConfig(nil)
	if err := tools.CheckWaitRules(cfg.WaitMode, cfg.WaitTargets); err != nil {
		return err
	}
	if w := waitTargetsUnused(cfg); w != "" {
		fmt.Fprintln(stderr, "gomcp: warning:", w)
	}
	if !o.auditOff() {
		cfg.Audit = listOnlyAudit{} // audit_log is listed as enabled
	}
	if _, err := tools.Register(nil, cfg); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tENABLED\tCHANGES HOST\tTITLE")
	for _, t := range tools.List(cfg) {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.Name, yesNo(t.Enabled), yesNo(t.Mutating), t.Title)
	}
	return tw.Flush()
}

func cmdToken(stdout io.Writer) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	_, err := fmt.Fprintln(stdout, hex.EncodeToString(b))
	return err
}

// pickSecret settles where a secret comes from when it can be given as a
// value (--token) or as a file holding it (--token-file), each with a
// GOMCP_* variable. A flag on the command line wins over the variables, as
// for every other flag; both flags together are an error. Between the two
// variables the value wins (GOMCP_TOKEN set in gomcp.env beats a
// GOMCP_TOKEN_FILE default). With neither, the file named credential in
// systemd's $CREDENTIALS_DIRECTORY is used if it exists (credential ""
// skips this).
func pickSecret(fs *flag.FlagSet, name string, val, file *string, credential string) error {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case set[name] && set[name+"-file"]:
		return fmt.Errorf("set --%s or --%s-file, not both", name, name)
	case set[name]:
		*file = ""
	case set[name+"-file"]:
		*val = ""
	case *val != "":
		*file = ""
	case *file == "" && credential != "":
		if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
			if p := filepath.Join(dir, credential); fileExists(p) {
				*file = p
			}
		}
	}
	return nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// readToken returns the bearer token from the flag or the file (not both).
func readToken(token, file string) (string, error) {
	if file == "" {
		return strings.TrimSpace(token), nil
	}
	if token != "" {
		return "", errors.New("set --token or --token-file, not both")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("reading the token: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", file)
	}
	return t, nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// envBool reads a boolean variable: 1, t, true, yes or on, or 0, f,
// false, no or off, in any case; unset or empty is false. Another value is
// an error.
func envBool(key string) (bool, error) { return envBoolOr(key, false) }

// envBoolOr is envBool with def for a variable that is unset or empty.
func envBoolOr(key string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(key))
	switch strings.ToLower(v) {
	case "":
		return def, nil
	case "1", "t", "true", "yes", "on":
		return true, nil
	case "0", "f", "false", "no", "off":
		return false, nil
	}
	return def, fmt.Errorf("%s=%q: use true or false", key, v)
}

func (s *state) envInt(name, key string, def int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return def
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		s.envErrs[name] = fmt.Errorf("%s: expected a decimal integer", key)
		return def
	}
	return n
}

// waitTargetsUnused warns about --wait-targets rules that nothing uses: with
// --wait-mode local (the default) they are read but ignored, so an operator
// who set them, without the mode, would otherwise watch waits fail with no
// clue in the log.
func waitTargetsUnused(cfg tools.Config) string {
	if len(cfg.WaitTargets) == 0 || cfg.WaitMode != tools.WaitModeLocal {
		return ""
	}
	return "--wait-targets is set but --wait-mode is local, so the rules are not used: " +
		"set --wait-mode allow to reach them (or block to reach all but them)"
}
