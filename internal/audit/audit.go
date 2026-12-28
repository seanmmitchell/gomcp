// Package audit keeps a lasting, queryable record of every tool call in
// SQLite (the default: a single local file, no server) or PostgreSQL (one
// database shared by many hosts). GORM reads and writes the records;
// goose applies the schema migrations embedded in the binary at startup.
package audit

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/glebarez/sqlite"
	"github.com/gofrs/flock"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/seanmmitchell/gomcp/internal/privfs"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

//go:embed migrations
var migrations embed.FS

// Drivers lists the supported databases.
var Drivers = []string{"sqlite", "postgres"}

// Options configure Open.
type Options struct {
	Driver  string // sqlite or postgres
	DataDir string // local state shared by the execution worker and its transports
	// DSN is the SQLite file path, or a PostgreSQL URL or key=value
	// connection string.
	DSN string
	// MaxOutput is the most bytes of a call's output to keep (0 keeps none,
	// negative keeps all). MaxArgs likewise bounds the arguments, and the
	// error.
	MaxOutput int
	MaxArgs   int
	// Host is the name this host's calls are recorded under (default: the
	// hostname, as the tools record it). In PostgreSQL, which several hosts
	// may share, Prune deletes only its calls. Query tells whether its
	// unfinished calls are still running.
	Host string
	// NoMigrate leaves the schema as it is and only checks that it is
	// current, for a database role that may not change it: it creates no
	// table, not even goose's. Migrate with the owner's role then (gomcp
	// audit migrate).
	NoMigrate bool
	// Logger gets the errors about results Finish could not store
	// (default: slog.Default()).
	Logger *slog.Logger
}

// Store is the audit log. It implements tools.Audit, tools.CallStarter and
// tools.SharedAudit.
type Store struct {
	db *gorm.DB // writes; for SQLite a single connection
	// read serves queries on connections of its own, so a long search
	// never holds up the recording of a call (SQLite's WAL lets readers
	// and the writer work at once). For PostgreSQL it is db: each query
	// takes its own connection from the pool anyway.
	read      *gorm.DB
	driver    string
	dialect   goose.Dialect
	host      string
	maxOutput int
	maxArgs   int
	migrated  []int64 // the migrations Open applied
	log       *slog.Logger
	bg        context.Context // ends when Close is called, and with it retry
	stopBg    context.CancelFunc

	mu          sync.Mutex
	activityDir string
	running     map[int64]*flock.Flock // the calls Begin recorded that Finish has not completed yet
	// kept holds, oldest first, the results Finish could not store. retry
	// stores them in the background, and Close a last time.
	kept      []keptResult
	retryDone chan struct{} // closed when the current background retry loop exits
	closed    bool
}

// keptResult is the result of a call that Finish could not store.
type keptResult struct {
	id   int64
	tool string
	res  result
}

// result is what Finish stores of a call: its result columns.
type result struct {
	finishedAt  time.Time
	durationMs  int64
	ok          bool
	err, output string // limited, as stored
	outputBytes int64
}

// The results Finish could not store are tried again (variables for the
// tests).
var (
	maxKept    = 1000             // past it the oldest is dropped
	retryFirst = time.Second      // the first pause, doubled after each failure
	retryMax   = 30 * time.Second // the longest pause
	// closeTimeout bounds Close's last try, so a database that is still
	// down does not hold up shutdown (TimeoutStopSec in the unit).
	closeTimeout = 3 * time.Second
)

// writeTimeout bounds each retry of a result, as the tools bound the
// first writes.
const writeTimeout = 5 * time.Second

// processStart is about when this process started: a call of its pid that
// started before is an earlier process's (the pid was used again, e.g.
// after a reboot or in a container, where gomcp is often pid 1).
var processStart = time.Now()

// toolCall is a row of tool_calls (schema: migrations/*/00001_tool_calls.sql).
type toolCall struct {
	ID          int64      `gorm:"column:id;primaryKey"`
	StartedAt   time.Time  `gorm:"column:started_at"`
	FinishedAt  *time.Time `gorm:"column:finished_at"` // nil while running and on pre-v4 records
	Finished    bool       `gorm:"column:finished"`    // false from the start of a call until its end (00002)
	PID         int64      `gorm:"column:pid"`         // the gomcp process that ran it (00002)
	DurationMs  int64      `gorm:"column:duration_ms"`
	Host        string     `gorm:"column:host"`
	Tool        string     `gorm:"column:tool"`
	Args        string     `gorm:"column:args"`
	OK          bool       `gorm:"column:ok"`
	Error       string     `gorm:"column:error"`
	Output      string     `gorm:"column:output"`
	OutputBytes int64      `gorm:"column:output_bytes"`
	Client      string     `gorm:"column:client"`
	SessionID   string     `gorm:"column:session_id"`
	RemoteAddr  string     `gorm:"column:remote_addr"`
	Transport   string     `gorm:"column:transport"`
	// AgentSession is the gomcp session (stateful mode) the call was made
	// in (00003).
	AgentSession string `gorm:"column:agent_session"`
}

func (toolCall) TableName() string { return "tool_calls" }

// postgresKeyword recognizes connection keywords used by PostgreSQL and pgx.
// Plain paths (including directories containing '=') remain valid.
func postgresKeyword(key string) bool {
	switch key {
	case "user", "password", "host", "hostaddr", "port", "dbname", "database", "service", "servicefile", "passfile",
		"sslmode", "sslrootcert", "sslcert", "sslkey", "sslcertmode", "sslnegotiation", "sslpassword", "sslsni",
		"krbspn", "krbsrvname", "min_protocol_version", "max_protocol_version", "require_auth",
		"statement_cache_capacity", "description_cache_capacity", "default_query_exec_mode",
		"connect_timeout", "application_name", "options", "target_session_attrs", "channel_binding", "search_path", "client_encoding":
		return true
	}
	return false
}

// Open connects to the database and migrates it to the current schema
// (unless o.NoMigrate).
func Open(ctx context.Context, o Options) (*Store, error) {
	var (
		dialector gorm.Dialector
		dialect   goose.Dialect
	)
	switch o.Driver {
	case "sqlite":
		if o.DSN == "" {
			return nil, errors.New("the SQLite audit database needs a file path")
		}
		value := strings.ToLower(strings.TrimSpace(o.DSN))
		if strings.HasPrefix(value, "file:") || value == ":memory:" || strings.Contains(o.DSN, "?") {
			return nil, errors.New("the SQLite audit DSN must be a plain file path without URI options or in-memory databases")
		}
		if err := prepareSQLiteFile(o.DSN); err != nil {
			return nil, err
		}
		dialect = goose.DialectSQLite3
	case "postgres":
		if o.DSN == "" {
			return nil, errors.New("the PostgreSQL audit database needs a DSN, e.g. postgres://user:pass@host/db")
		}
		dialector, dialect = postgres.Open(o.DSN), goose.DialectPostgres
	default:
		return nil, fmt.Errorf("unknown audit database %q (use %s)", o.Driver, strings.Join(Drivers, " or "))
	}
	// Several gomcp processes may open a new SQLite file at once (the
	// service and an SSH session): switching it to WAL and the first
	// migration race, and the losers see "database is locked" or a table
	// or column the winner just created. Trying again finds the file ready.
	// (PostgreSQL migrations take an advisory lock instead, see migrateUp.)
	var (
		db      *gorm.DB
		applied []int64
		err     error
	)
	for attempt, delay := 1, 100*time.Millisecond; ; attempt, delay = attempt+1, delay*2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if o.Driver == "sqlite" {
			dialector = sqlite.Open(sqliteDSN(ctx, o.DSN))
		}
		db, applied, err = connect(ctx, dialector, dialect, o.Driver, !o.NoMigrate)
		if err == nil || o.Driver != "sqlite" || attempt == 6 || !sqliteContended(err) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, err
	}
	st := &Store{db: db, read: db, driver: o.Driver, dialect: dialect, host: o.Host,
		maxOutput: o.MaxOutput, maxArgs: o.MaxArgs, migrated: applied, log: o.Logger, running: make(map[int64]*flock.Flock)}
	if o.Driver == "sqlite" && o.DataDir == "" {
		o.DataDir = filepath.Dir(o.DSN)
	}
	if o.DataDir != "" {
		st.activityDir = filepath.Join(o.DataDir, "active-calls")
	}
	if st.host == "" {
		st.host, _ = os.Hostname()
	}
	if st.log == nil {
		st.log = slog.Default()
	}
	st.bg, st.stopBg = context.WithCancel(context.Background())
	if o.Driver == "sqlite" {
		// audit_log cannot write through the query pool.
		if st.read, err = openReader(ctx, sqliteDSN(ctx, o.DSN)+"&_pragma=query_only(1)"); err != nil {
			closeDB(db)
			return nil, err
		}
	}
	return st, nil
}

// The driver applies connection pragmas before GORM's first version query,
// without accepting a context. Limit the wait for the WAL lock to the time
// left for this attempt. Subsequent tool writes use the normal busy timeout.
func sqliteDSN(ctx context.Context, path string) string {
	const busy = 5 * time.Second
	openWait := busy
	if deadline, ok := ctx.Deadline(); ok {
		openWait = max(0, min(busy, time.Until(deadline)))
	}
	return fmt.Sprintf("%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(%d)",
		path, openWait.Milliseconds(), busy.Milliseconds())
}

// connect opens the database and migrates it, or with migrate false checks
// that it needs no migration. It returns the migrations it applied.
func connect(ctx context.Context, dialector gorm.Dialector, dialect goose.Dialect, driver string, migrate bool) (*gorm.DB, []int64, error) {
	// Ping below with the caller's deadline, including the first connection.
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true, DisableAutomaticPing: true})
	if err != nil {
		return nil, nil, fmt.Errorf("opening the %s audit database: %w", driver, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, err
	}
	if driver == "sqlite" {
		sqlDB.SetMaxOpenConns(1) // one writer; avoids SQLITE_BUSY between our own connections
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, nil, fmt.Errorf("connecting to the %s audit database: %w", driver, err)
	}
	var applied []int64
	if migrate {
		applied, err = migrateUp(ctx, dialect, driver, sqlDB)
	} else {
		err = checkSchema(ctx, dialect, driver, sqlDB)
	}
	if err != nil {
		sqlDB.Close()
		return nil, nil, err
	}
	return db, applied, nil
}

// openReader opens the connections queries use on a SQLite file that
// connect has opened (and migrated) already.
func openReader(ctx context.Context, dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true, DisableAutomaticPing: true})
	if err != nil {
		return nil, fmt.Errorf("opening the sqlite audit database for queries: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(2) // two searches at once; more wait their turn
	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("opening the sqlite audit database for queries: %w", err)
	}
	return db, nil
}

func closeDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// sqliteContended reports whether err comes from another process setting
// up the same SQLite file at the same time.
func sqliteContended(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"database is locked", "sqlite_busy", "already exists", "unique constraint", "duplicate column"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// A server setting can precede the connection keywords. Look for two
// assignments separated by whitespace, not just two '=' signs in a path.
var postgresAssignments = regexp.MustCompile(`(?s)^[a-z_][a-z0-9_.]*\s*=.*\s+[a-z_][a-z0-9_.]*\s*=`)

// prepareSQLiteFile creates the database file and its directory private
// to the user (the log holds commands and their output). It refuses ones
// that are not (see privfs): a symlink, another user's, a directory others
// can write (or under one another user can change) or a file others can
// read. SQLite gives the -wal and -shm files the database's mode; existing
// ones are checked as well.
func prepareSQLiteFile(path string) error {
	value := strings.ToLower(strings.TrimSpace(path))
	key, _, pair := strings.Cut(value, "=")
	if strings.HasPrefix(value, "postgres://") || strings.HasPrefix(value, "postgresql://") ||
		pair && (postgresKeyword(strings.TrimSpace(key)) || postgresAssignments.MatchString(value)) {
		return errors.New("PostgreSQL connection string supplied for SQLite: set --audit-db postgres")
	}
	if err := privfs.MkdirAll(filepath.Dir(path)); err != nil {
		return fmt.Errorf("audit database: %w", err)
	}
	f, err := privfs.OpenFile(path)
	if err != nil {
		return fmt.Errorf("audit database: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("audit database: %w", err)
	}
	for _, ext := range []string{"-wal", "-shm"} {
		if err := privfs.CheckFile(path + ext); err != nil {
			return fmt.Errorf("audit database: %w", err)
		}
	}
	return nil
}

// provider returns the goose provider of the embedded migrations.
func provider(dialect goose.Dialect, driver string, db *sql.DB, locked bool) (*goose.Provider, error) {
	dir, err := fs.Sub(migrations, "migrations/"+driver)
	if err != nil {
		return nil, err
	}
	var opts []goose.ProviderOption
	if driver == "postgres" && locked {
		// Many hosts may start against a new database at once: a session
		// advisory lock lets one migrate while the others wait.
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return nil, fmt.Errorf("audit migrations: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	}
	p, err := goose.NewProvider(dialect, db, dir, opts...)
	if err != nil {
		return nil, fmt.Errorf("audit migrations: %w", err)
	}
	return p, nil
}

// migrateUp applies the embedded goose migrations for the driver and
// returns the versions it applied.
func migrateUp(ctx context.Context, dialect goose.Dialect, driver string, db *sql.DB) ([]int64, error) {
	p, err := provider(dialect, driver, db, true)
	if err != nil {
		return nil, err
	}
	res, err := p.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrating the audit database: %w", err)
	}
	var applied []int64
	for _, r := range res {
		applied = append(applied, r.Source.Version)
	}
	return applied, nil
}

// checkSchema fails unless the database has every embedded migration. It
// only reads: SELECT on goose_db_version, and the catalog to find it.
func checkSchema(ctx context.Context, dialect goose.Dialect, driver string, db *sql.DB) error {
	p, err := provider(dialect, driver, db, false)
	if err != nil {
		return err
	}
	// goose creates goose_db_version when it is missing, even to read the
	// version: a table the host role created would then block the owner's
	// migration. Look for it first, where goose does.
	exists := `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'goose_db_version'`
	if driver == "postgres" {
		exists = `SELECT count(*) FROM pg_tables WHERE (current_schema() IS NULL OR schemaname = current_schema()) AND tablename = 'goose_db_version'`
	}
	var n int
	if err := db.QueryRowContext(ctx, exists).Scan(&n); err != nil {
		return fmt.Errorf("checking the audit database schema (with --audit-migrate=false): %w", err)
	}
	sources := p.ListSources()
	current, target := int64(0), sources[len(sources)-1].Version
	if n > 0 {
		current, target, err = p.GetVersions(ctx)
		if err != nil {
			return fmt.Errorf("checking the audit database schema (with --audit-migrate=false): %w; run `gomcp audit migrate` with the database owner's DSN first", err)
		}
	}
	if current < target {
		return fmt.Errorf("the audit database schema is at version %d and this gomcp needs %d: run `gomcp audit migrate` with the database owner's DSN (--audit-migrate=false does not migrate)", current, target)
	}
	return nil
}

// Migrated returns the migrations Open applied, and the schema version.
func (s *Store) Migrated(ctx context.Context) (applied []int64, version int64, err error) {
	sqlDB, err := s.db.DB()
	if err != nil {
		return nil, 0, err
	}
	p, err := provider(s.dialect, s.driver, sqlDB, false)
	if err != nil {
		return nil, 0, err
	}
	version, _, err = p.GetVersions(ctx)
	return s.migrated, version, err
}

// WaitForResults keeps a disconnected worker alive until its accepted results
// have been stored, or the worker itself is asked to shut down. Call it after
// the last writer returns, before Close cancels background retries.
func (s *Store) WaitForResults(ctx context.Context) {
	s.mu.Lock()
	done := s.retryDone
	s.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Close stores the results Finish could not store, giving up after
// closeTimeout, and closes the database.
func (s *Store) Close() error {
	s.mu.Lock()
	again, busy := s.closed, s.retryDone != nil || len(s.kept) > 0
	s.closed = true
	for id, lock := range s.running {
		releaseActivity(lock)
		delete(s.running, id)
	}
	s.mu.Unlock()
	if again {
		return nil
	}
	s.stopBg()
	if busy {
		s.flush()
	}
	var err error
	if s.read != s.db {
		err = closeDB(s.read)
	}
	return errors.Join(err, closeDB(s.db))
}

// flush tries a last time to store the kept results, for at most
// closeTimeout: a write still going on then is left behind (SQLite does
// not stop waiting for a lock when its context ends), and the database
// closed under it.
func (s *Store) flush() {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		s.WaitForResults(context.Background()) // for a retry under way
		done <- s.storeKept(ctx)
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.mu.Lock()
	var ids []int64
	for _, k := range s.kept {
		ids = append(ids, k.id)
	}
	s.mu.Unlock()
	if len(ids) > 0 {
		s.log.Error("audit: the results of these calls could not be stored; their records stay unfinished", "records", ids, "error", err)
	}
}

// row turns a call into a complete row.
func (s *Store) row(c tools.CallRecord) toolCall {
	return toolCall{
		StartedAt:   c.Started.UTC(),
		Finished:    true,
		PID:         int64(c.PID),
		DurationMs:  c.Duration.Milliseconds(),
		Host:        text(c.Host),
		Tool:        text(c.Tool),
		Args:        text(limitMiddle(c.Args, s.maxArgs)),
		OK:          c.OK,
		Error:       text(limitMiddle(c.Error, s.maxArgs)),
		Output:      text(limit(c.Output, s.maxOutput)),
		OutputBytes: int64(len(c.Output)),
		Client:      text(c.Client),
		SessionID:   text(c.Session),
		RemoteAddr:  text(c.Remote),
		Transport:   text(c.Transport),

		AgentSession: text(c.AgentSession),
	}
}

// Callers that submit a result directly may omit its timestamp. Take the
// wall clock before the write, so a store retry keeps the same finish time.
func completionTime(c tools.CallRecord) time.Time {
	if c.Finished.IsZero() {
		return time.Now().UTC()
	}
	return c.Finished.UTC()
}

// Record stores one call that has ended.
func (s *Store) Record(ctx context.Context, c tools.CallRecord) error {
	row := s.row(c)
	finished := completionTime(c)
	row.FinishedAt = &finished
	return s.db.WithContext(ctx).Create(&row).Error
}

// Begin records a call that is starting, before the tool runs, and returns
// the id Finish completes it with. Until then the call shows as running, or
// as interrupted once its process is gone.
func (s *Store) Begin(ctx context.Context, c tools.CallRecord) (int64, error) {
	c.Duration, c.OK, c.Error, c.Output = 0, false, "", ""
	row := s.row(c)
	row.Finished = false
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return 0, err
	}
	// The INSERT assigns the id: a query in the moment between its commit
	// and this may still show the new call as unfinished.
	var lock *flock.Flock
	if s.activityDir != "" && row.PID == int64(os.Getpid()) && row.Host == text(s.host) {
		var err error
		lock, err = s.lockCall(row)
		if err != nil {
			s.log.Warn("audit: other processes cannot verify this call's activity", "record", row.ID, "error", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		releaseActivity(lock)
		return 0, errors.New("audit store closed")
	}
	s.running[row.ID] = lock
	return row.ID, nil
}

// The receipt ID and start time identify one invocation. PostgreSQL stores
// timestamps at microsecond precision. The file holds no arguments or output.
func (s *Store) activityPath(r toolCall) string {
	return filepath.Join(s.activityDir, fmt.Sprintf("%d-%d-%d.lock", r.PID, r.ID, r.StartedAt.UnixMicro()))
}

func (s *Store) lockCall(r toolCall) (*flock.Flock, error) {
	if err := privfs.MkdirAll(s.activityDir); err != nil {
		return nil, err
	}
	lock := flock.New(s.activityPath(r), flock.SetFlag(os.O_CREATE|os.O_EXCL|os.O_RDWR))
	// A health probe can briefly take a shared lock between file creation
	// and our exclusive lock. Let it finish before the tool starts.
	if err := lock.Lock(); err != nil {
		return nil, err
	}
	return lock, nil
}

func releaseActivity(lock *flock.Flock) {
	if lock != nil {
		lock.Close()
		os.Remove(lock.Path())
	}
}

// Concurrent observers use shared locks and never create a missing file.
// Only the worker holds an exclusive lock, until Finish or process exit.
func (s *Store) hasActivityLock(r toolCall) bool {
	if s.activityDir == "" {
		return false
	}
	return activityFileLocked(s.activityPath(r))
}

// Finish completes the record Begin made with the call's result. It
// changes only the result columns: duration_ms, ok, error, output,
// output_bytes, finished and finished_at. A result it cannot store (the database is
// down or locked) is kept, up to maxKept, and tried again in the
// background with growing pauses, and a last time by Close. Until then
// this process shows the retained result and other processes see an unfinished record.
func (s *Store) Finish(ctx context.Context, id int64, c tools.CallRecord) error {
	// The call shows as running until its result is stored or kept, and
	// then with its result (Query looks for a kept one first).
	defer func() {
		s.mu.Lock()
		releaseActivity(s.running[id])
		delete(s.running, id)
		s.mu.Unlock()
	}()
	res := result{
		finishedAt:  completionTime(c),
		durationMs:  c.Duration.Milliseconds(),
		ok:          c.OK,
		err:         text(limitMiddle(c.Error, s.maxArgs)),
		output:      text(limit(c.Output, s.maxOutput)),
		outputBytes: int64(len(c.Output)),
	}
	err := s.complete(ctx, id, res)
	if err != nil && !errors.Is(err, errGone) && s.keep(keptResult{id: id, tool: c.Tool, res: res}) {
		return fmt.Errorf("%w (the result is kept to be stored later)", err)
	}
	s.forget(id) // stored now, or nothing to store it in
	return err
}

// errGone is the error of a record that is not there (pruned or deleted).
var errGone = errors.New("gone")

// complete stores the result of record id.
func (s *Store) complete(ctx context.Context, id int64, r result) error {
	res := s.db.WithContext(ctx).Model(&toolCall{}).Where("id = ?", id).Updates(map[string]any{
		"duration_ms":  r.durationMs,
		"ok":           r.ok,
		"error":        r.err,
		"output":       r.output,
		"output_bytes": r.outputBytes,
		"finished":     true,
		"finished_at":  r.finishedAt,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("audit record %d is %w", id, errGone)
	}
	return nil
}

// keep queues k for retry, in place of an earlier result of the same
// call, and starts retry if it is not running. A full queue drops its
// oldest result. It reports false after Close.
func (s *Store) keep(k keptResult) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	var dropped *keptResult
	if i := slices.IndexFunc(s.kept, func(o keptResult) bool { return o.id == k.id }); i >= 0 {
		s.kept[i] = k
	} else {
		if len(s.kept) >= maxKept {
			dropped = &keptResult{id: s.kept[0].id, tool: s.kept[0].tool}
			s.kept = slices.Delete(s.kept, 0, 1)
		}
		s.kept = append(s.kept, k)
	}
	if s.retryDone == nil {
		s.retryDone = make(chan struct{})
		go s.retry(s.retryDone)
	}
	s.mu.Unlock()
	if dropped != nil {
		s.log.Error("audit: too many call results wait to be stored; dropping the oldest, its record stays unfinished",
			"record", dropped.id, "tool", dropped.tool, "kept", maxKept)
	}
	return true
}

// forget drops the kept result of record id, if there is one.
func (s *Store) forget(id int64) {
	s.mu.Lock()
	s.kept = slices.DeleteFunc(s.kept, func(k keptResult) bool { return k.id == id })
	s.mu.Unlock()
}

// keptFor returns the result of record id that waits to be stored.
func (s *Store) keptFor(id int64) (result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.kept {
		if k.id == id {
			return k.res, true
		}
	}
	return result{}, false
}

// keptIDs returns the records whose kept result matches.
func (s *Store) keptIDs(match func(result) bool) []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	for _, k := range s.kept {
		if match(k.res) {
			ids = append(ids, k.id)
		}
	}
	return ids
}

// retry stores the kept results in the background, with a pause before
// each try that doubles while the database stays down, until none is
// left or Close is called.
func (s *Store) retry(done chan struct{}) {
	defer close(done)
	for delay := retryFirst; ; {
		select {
		case <-s.bg.Done():
			return
		case <-time.After(delay):
		}
		err := s.storeKept(s.bg)
		s.mu.Lock()
		if len(s.kept) == 0 {
			s.retryDone = nil
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if err != nil {
			delay = min(2*delay, retryMax)
		} else {
			delay = retryFirst // results were kept since
		}
	}
}

// storeKept stores the kept results, oldest first, until one fails: the
// database is still down. It returns that error.
func (s *Store) storeKept(ctx context.Context) error {
	for {
		s.mu.Lock()
		if len(s.kept) == 0 {
			s.mu.Unlock()
			return nil
		}
		k := s.kept[0]
		s.mu.Unlock()
		wctx, cancel := context.WithTimeout(ctx, writeTimeout)
		err := s.complete(wctx, k.id, k.res)
		cancel()
		if err != nil && !errors.Is(err, errGone) {
			return err
		}
		s.forget(k.id)
		if err == nil {
			s.log.Info("audit: stored the result of a call after trying again", "record", k.id, "tool", k.tool)
		}
	}
}

// text makes s storable in every dialect: PostgreSQL rejects a NUL byte or
// invalid UTF-8 in a TEXT column, which would drop the whole record. NUL
// bytes become ␀ (U+2400, SYMBOL FOR NULL) and invalid bytes U+FFFD, so the
// record shows that they were there; output_bytes keeps the raw size.
// Query filters go through it too, so a search for a NUL finds them.
func text(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	return strings.ReplaceAll(s, "\x00", "\u2400")
}

// limit keeps the first max bytes of s (all if max < 0, none if 0), cut
// at a character boundary, and notes how many bytes it dropped. It works
// on the raw bytes, before text(), so --audit-output counts what the tool
// returned and the note agrees with output_bytes.
func limit(s string, max int) string {
	switch {
	case max < 0 || len(s) <= max:
		return s
	case max == 0:
		return ""
	}
	cut := max
	for k := 0; k < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); k++ {
		cut-- // do not split a UTF-8 sequence
	}
	return s[:cut] + fmt.Sprintf("\n… [%d more bytes not stored]", len(s)-cut)
}

// limitMiddle is limit for the arguments and the error: it keeps the first
// and the last max/2 bytes of s, as the end of a long command or message
// matters as much as its start (padding in front must not hide it).
func limitMiddle(s string, max int) string {
	switch {
	case max < 0 || len(s) <= max:
		return s
	case max == 0:
		return ""
	}
	head, tail := max/2, len(s)-(max-max/2)
	for k := 0; k < utf8.UTFMax-1 && head > 0 && !utf8.RuneStart(s[head]); k++ {
		head-- // do not split a UTF-8 sequence
	}
	for k := 0; k < utf8.UTFMax-1 && tail < len(s) && !utf8.RuneStart(s[tail]); k++ {
		tail++
	}
	return s[:head] + fmt.Sprintf(" … [%d bytes not stored] … ", tail-head) + s[tail:]
}

// Query returns the matching calls, newest first. It returns when ctx ends
// even if the database is still busy with the query: SQLite cannot stop a
// statement once it is stepping through rows, so a long search goes on in
// the background, on a connection of its own.
func (s *Store) Query(ctx context.Context, q tools.AuditQuery) ([]tools.CallRecord, error) {
	limit := q.Limit
	out, next, err := s.queryPage(ctx, q)
	for next != 0 {
		q.BeforeID, q.Limit = next, limit-len(out)
		var more []tools.CallRecord
		more, next, err = s.queryPage(ctx, q)
		out = append(out, more...)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// queryPage returns a continuation only when the SQL limit was reached and a
// newly completed call was filtered out while applying queued results.
func (s *Store) queryPage(ctx context.Context, q tools.AuditQuery) ([]tools.CallRecord, int64, error) {
	tx := s.read.WithContext(ctx).Model(&toolCall{})
	// Filters go through text() like the stored values, so a search for a
	// NUL byte matches its stored \x00 form (and PostgreSQL accepts it).
	q.Tool, q.Host, q.Contains, q.AgentSession = text(q.Tool), text(q.Host), text(q.Contains), text(q.AgentSession)
	if q.ID != 0 {
		tx = tx.Where("id = ?", q.ID)
	}
	if q.BeforeID > 0 {
		tx = tx.Where("id < ?", q.BeforeID)
	}
	if q.Tool != "" {
		tx = tx.Where("tool = ?", q.Tool)
	}
	if q.Host != "" {
		tx = tx.Where("host = ?", q.Host)
	}
	if q.AgentSession != "" {
		tx = tx.Where("agent_session = ?", q.AgentSession)
	}
	if !q.Since.IsZero() {
		tx = tx.Where("started_at >= ?", q.Since.UTC())
	}
	// A call whose result waits to be stored (see Finish) has none in the
	// database yet: these filters go by the kept result instead, in SQL, so
	// that the limit counts the calls they let through.
	if q.Failed {
		tx = tx.Where("(ok = ? OR finished = ?)", false, false)
		if ids := s.keptIDs(func(r result) bool { return r.ok }); len(ids) > 0 {
			tx = tx.Where("id NOT IN ?", ids)
		}
	}
	if q.Contains != "" {
		like := "LIKE" // case-insensitive for ASCII in SQLite
		if s.driver == "postgres" {
			like = "ILIKE"
		}
		pat := "%" + escapeLike(q.Contains) + "%"
		where := fmt.Sprintf(`args %[1]s ? ESCAPE '\' OR output %[1]s ? ESCAPE '\' OR error %[1]s ? ESCAPE '\'`, like)
		vars := []any{pat, pat, pat}
		sub := strings.ToLower(q.Contains)
		if ids := s.keptIDs(func(r result) bool {
			return strings.Contains(strings.ToLower(r.output), sub) || strings.Contains(strings.ToLower(r.err), sub)
		}); len(ids) > 0 {
			where += " OR id IN ?"
			vars = append(vars, ids)
		}
		tx = tx.Where(where, vars...)
	}
	if q.Limit > 0 {
		tx = tx.Limit(q.Limit)
	}
	var rows []toolCall
	found := make(chan error, 1)
	go func() { found <- tx.Order("id DESC").Find(&rows).Error }()
	select {
	case err := <-found:
		if err != nil {
			return nil, 0, err
		}
	case <-ctx.Done():
		return nil, 0, context.Cause(ctx)
	}
	out := make([]tools.CallRecord, 0, len(rows))
	for _, r := range rows {
		c := tools.CallRecord{
			ID:        r.ID,
			Started:   r.StartedAt,
			Duration:  time.Duration(r.DurationMs) * time.Millisecond,
			Host:      r.Host,
			Tool:      r.Tool,
			Args:      r.Args,
			OK:        r.OK,
			Error:     r.Error,
			Output:    r.Output,
			Client:    r.Client,
			Session:   r.SessionID,
			Remote:    r.RemoteAddr,
			Transport: r.Transport,
			PID:       int(r.PID),

			AgentSession: r.AgentSession,
		}
		if r.FinishedAt != nil {
			c.Finished = *r.FinishedAt
		}
		if !r.Finished {
			if res, ok := s.keptFor(r.ID); ok {
				// The call ended in this process; its result waits to be
				// stored (see Finish).
				c.Finished = res.finishedAt
				c.Duration = time.Duration(res.durationMs) * time.Millisecond
				c.OK, c.Error, c.Output = res.ok, res.err, res.output
				if q.Failed && c.OK { // kept since the query was built
					continue
				}
			} else {
				c.State = s.state(r)
			}
		}
		out = append(out, c)
	}
	if len(rows) == q.Limit && len(out) < len(rows) {
		return out, rows[len(rows)-1].ID, nil
	}
	return out, 0, nil
}

// Activity counts other calls with a live owner on this host. Read only
// identities, so health never loads arguments, output or completed history.
func (s *Store) Activity(ctx context.Context) (tools.Activity, error) {
	var activity tools.Activity
	var pending []toolCall
	err := s.read.WithContext(ctx).Select("id", "pid", "host", "started_at", "agent_session").Where("finished = ? AND host = ? AND tool <> ?", false, text(s.host), "guest_health").Find(&pending).Error
	if err != nil {
		return activity, err
	}
	owners := make(map[int64]bool)
	sessions := make(map[string]bool)
	for _, r := range pending {
		if err := ctx.Err(); err != nil {
			return tools.Activity{}, err
		}
		if _, kept := s.keptFor(r.ID); kept {
			continue
		}
		switch s.state(r) {
		case tools.StateRunning:
			activity.Calls++
			owners[r.PID] = true
			if r.AgentSession != "" {
				sessions[r.AgentSession] = true
			}
		case tools.StateUnfinished:
			activity.Unverified++
		}
	}
	activity.Processes, activity.Sessions = len(owners), len(sessions)
	return activity, nil
}

// state distinguishes confirmed running calls (owned here or holding a local
// activity lock), interrupted calls (their process is gone), and unknowns.
func (s *Store) state(r toolCall) string {
	if r.Host != text(s.host) || r.PID <= 0 {
		return tools.StateUnfinished
	}
	if int(r.PID) == os.Getpid() {
		s.mu.Lock()
		_, running := s.running[r.ID]
		s.mu.Unlock()
		switch {
		case running || s.hasActivityLock(r):
			return tools.StateRunning
		case r.StartedAt.Before(processStart):
			return tools.StateInterrupted // an earlier process with this pid
		}
		return tools.StateUnfinished // e.g. completing its record failed
	}
	// The kernel releases the call-specific lock on exit. A held lock is
	// stronger evidence than an estimated process start time or a PID seen
	// from a transport in a different process namespace.
	if s.hasActivityLock(r) {
		return tools.StateRunning
	}
	alive, started, known := processInfo(int(r.PID))
	switch {
	case known && !alive:
		return tools.StateInterrupted
	case known && started.After(r.StartedAt.Add(time.Second)):
		return tools.StateInterrupted // a later process with this pid
	default:
		return tools.StateUnfinished // a live PID alone cannot confirm this call
	}
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Prune expires completed results by end time. An unfinished receipt may
// still be starting or awaiting a result retry in a different process.
// Process visibility and wall clocks cannot authorize deleting that receipt.
func (s *Store) Prune(ctx context.Context, age time.Duration) (int64, error) {
	cutoff := time.Now().Add(-age).UTC()
	// Older writers can still finish calls after migration. Only their NULL
	// timestamps need the historical start-plus-duration approximation.
	write := s.db.WithContext(ctx).Where("finished = ?", true)
	legacy := s.read.WithContext(ctx).Select("id", "started_at", "duration_ms").
		Where("finished = ? AND finished_at IS NULL AND started_at < ?", true, cutoff)
	if s.Shared() {
		write = write.Where("host = ?", text(s.host))
		legacy = legacy.Where("host = ?", text(s.host))
	}
	// Use independent sessions for each deletion's predicates.
	write = write.Session(&gorm.Session{})
	res := write.Where("finished_at < ?", cutoff).Delete(&toolCall{})
	count := res.RowsAffected
	if res.Error != nil {
		return count, res.Error
	}
	var rows []toolCall
	err := legacy.FindInBatches(&rows, 256, func(_ *gorm.DB, _ int) error {
		var expired []int64
		for _, r := range rows {
			if r.StartedAt.Add(time.Duration(r.DurationMs) * time.Millisecond).Before(cutoff) {
				expired = append(expired, r.ID)
			}
		}
		if len(expired) == 0 {
			return nil
		}
		res := write.Where("finished_at IS NULL AND id IN ?", expired).Delete(&toolCall{})
		count += res.RowsAffected
		return res.Error
	}).Error
	return count, err
}

// Shared reports whether other hosts may record into the store too: a
// PostgreSQL database may be shared, a SQLite file is this machine's. It
// implements tools.SharedAudit.
func (s *Store) Shared() bool { return s.driver == "postgres" }

// Host is the name of this host's calls.
func (s *Store) Host() string { return s.host }
