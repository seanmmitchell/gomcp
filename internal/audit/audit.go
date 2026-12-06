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
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/glebarez/sqlite"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

//go:embed migrations
var migrations embed.FS

// Drivers lists the supported databases.
var Drivers = []string{"sqlite", "postgres"}

// Options configure Open.
type Options struct {
	Driver string // sqlite or postgres
	// DSN is the SQLite file path, or a PostgreSQL URL or key=value
	// connection string.
	DSN string
	// MaxOutput is the most bytes of a call's output to keep (0 keeps none,
	// negative keeps all). MaxArgs likewise bounds the arguments.
	MaxOutput int
	MaxArgs   int
}

// Store is the audit log. It implements tools.Audit.
type Store struct {
	db        *gorm.DB
	driver    string
	maxOutput int
	maxArgs   int
}

// toolCall is a row of tool_calls (schema: migrations/*/00001_tool_calls.sql).
type toolCall struct {
	ID          int64     `gorm:"column:id;primaryKey"`
	StartedAt   time.Time `gorm:"column:started_at"`
	DurationMs  int64     `gorm:"column:duration_ms"`
	Host        string    `gorm:"column:host"`
	Tool        string    `gorm:"column:tool"`
	Args        string    `gorm:"column:args"`
	OK          bool      `gorm:"column:ok"`
	Error       string    `gorm:"column:error"`
	Output      string    `gorm:"column:output"`
	OutputBytes int64     `gorm:"column:output_bytes"`
	Client      string    `gorm:"column:client"`
	SessionID   string    `gorm:"column:session_id"`
	RemoteAddr  string    `gorm:"column:remote_addr"`
	Transport   string    `gorm:"column:transport"`
}

func (toolCall) TableName() string { return "tool_calls" }

// Open connects to the database and migrates it to the current schema.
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
		if err := prepareSQLiteFile(o.DSN); err != nil {
			return nil, err
		}
		// WAL and a busy timeout let several gomcp processes (one per SSH
		// session plus the service) share the file.
		dsn := o.DSN + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
		dialector, dialect = sqlite.Open(dsn), goose.DialectSQLite3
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
	// the winner just created. Trying again finds the file ready.
	// (PostgreSQL migrations take an advisory lock instead, see migrate.)
	var (
		db  *gorm.DB
		err error
	)
	for attempt, delay := 1, 100*time.Millisecond; ; attempt, delay = attempt+1, delay*2 {
		db, err = connect(ctx, dialector, dialect, o.Driver)
		if err == nil || o.Driver != "sqlite" || attempt == 6 || !sqliteContended(err) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, err
	}
	return &Store{db: db, driver: o.Driver, maxOutput: o.MaxOutput, maxArgs: o.MaxArgs}, nil
}

// connect opens the database and migrates it.
func connect(ctx context.Context, dialector gorm.Dialector, dialect goose.Dialect, driver string) (*gorm.DB, error) {
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true})
	if err != nil {
		return nil, fmt.Errorf("opening the %s audit database: %w", driver, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	if driver == "sqlite" {
		sqlDB.SetMaxOpenConns(1) // one writer; avoids SQLITE_BUSY between our own connections
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("connecting to the %s audit database: %w", driver, err)
	}
	if err := migrate(ctx, dialect, driver, sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return db, nil
}

// sqliteContended reports whether err comes from another process setting
// up the same SQLite file at the same time.
func sqliteContended(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"database is locked", "sqlite_busy", "already exists", "unique constraint"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// prepareSQLiteFile creates the database file and its directory private
// to the user (the log holds commands and their output).
func prepareSQLiteFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("audit database: %w", err)
	}
	return f.Close()
}

// migrate applies the embedded goose migrations for the driver.
func migrate(ctx context.Context, dialect goose.Dialect, driver string, db *sql.DB) error {
	dir, err := fs.Sub(migrations, "migrations/"+driver)
	if err != nil {
		return err
	}
	var opts []goose.ProviderOption
	if driver == "postgres" {
		// Many hosts may start against a new database at once: a session
		// advisory lock lets one migrate while the others wait.
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return fmt.Errorf("audit migrations: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	}
	p, err := goose.NewProvider(dialect, db, dir, opts...)
	if err != nil {
		return fmt.Errorf("audit migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrating the audit database: %w", err)
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Record stores one call.
func (s *Store) Record(ctx context.Context, c tools.CallRecord) error {
	row := toolCall{
		StartedAt:   c.Started.UTC(),
		DurationMs:  c.Duration.Milliseconds(),
		Host:        text(c.Host),
		Tool:        text(c.Tool),
		Args:        text(limit(c.Args, s.maxArgs)),
		OK:          c.OK,
		Error:       text(c.Error),
		Output:      text(limit(c.Output, s.maxOutput)),
		OutputBytes: int64(len(c.Output)),
		Client:      text(c.Client),
		SessionID:   text(c.Session),
		RemoteAddr:  text(c.Remote),
		Transport:   text(c.Transport),
	}
	return s.db.WithContext(ctx).Create(&row).Error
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

// Query returns the matching calls, newest first.
func (s *Store) Query(ctx context.Context, q tools.AuditQuery) ([]tools.CallRecord, error) {
	tx := s.db.WithContext(ctx).Model(&toolCall{})
	// Filters go through text() like the stored values, so a search for a
	// NUL byte matches its stored \x00 form (and PostgreSQL accepts it).
	q.Tool, q.Host, q.Contains = text(q.Tool), text(q.Host), text(q.Contains)
	if q.ID != 0 {
		tx = tx.Where("id = ?", q.ID)
	}
	if q.Tool != "" {
		tx = tx.Where("tool = ?", q.Tool)
	}
	if q.Host != "" {
		tx = tx.Where("host = ?", q.Host)
	}
	if !q.Since.IsZero() {
		tx = tx.Where("started_at >= ?", q.Since.UTC())
	}
	if q.Failed {
		tx = tx.Where("ok = ?", false)
	}
	if q.Contains != "" {
		like := "LIKE" // case-insensitive for ASCII in SQLite
		if s.driver == "postgres" {
			like = "ILIKE"
		}
		pat := "%" + escapeLike(q.Contains) + "%"
		tx = tx.Where(fmt.Sprintf(`args %[1]s ? ESCAPE '\' OR output %[1]s ? ESCAPE '\' OR error %[1]s ? ESCAPE '\'`, like), pat, pat, pat)
	}
	if q.Limit > 0 {
		tx = tx.Limit(q.Limit)
	}
	var rows []toolCall
	if err := tx.Order("id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]tools.CallRecord, len(rows))
	for i, r := range rows {
		out[i] = tools.CallRecord{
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
		}
	}
	return out, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Prune deletes calls older than age and returns how many it deleted.
func (s *Store) Prune(ctx context.Context, age time.Duration) (int64, error) {
	res := s.db.WithContext(ctx).Where("started_at < ?", time.Now().Add(-age).UTC()).Delete(&toolCall{})
	return res.RowsAffected, res.Error
}
