package audit

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/pressly/goose/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

// deadPID returns the id of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// exerciseBeginFinish records calls in two steps and checks what the
// store says about the ones that have no result. st records the calls of
// host kali.
func exerciseBeginFinish(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	get := func(id int64) tools.CallRecord {
		t.Helper()
		recs, err := st.Query(ctx, tools.AuditQuery{ID: id})
		if err != nil || len(recs) != 1 {
			t.Fatalf("record %d: %d records (%v)", id, len(recs), err)
		}
		return recs[0]
	}
	begin := func(host string, pid int, args string) int64 {
		t.Helper()
		id, err := st.Begin(ctx, tools.CallRecord{Started: time.Now(), Host: host, Tool: "bash", Args: args, PID: pid, Client: "c 1"})
		if err != nil || id == 0 {
			t.Fatalf("begin: %d, %v", id, err)
		}
		return id
	}

	// A call in this process is running until it is finished.
	id := begin("kali", os.Getpid(), `{"command":"make"}`)
	if r := get(id); r.State != tools.StateRunning || r.OK || r.Args != `{"command":"make"}` || r.PID != os.Getpid() || r.Client != "c 1" {
		t.Errorf("a call that started: %+v", r)
	}
	if err := st.Finish(ctx, id, tools.CallRecord{Duration: 1500 * time.Millisecond, OK: true, Output: "built"}); err != nil {
		t.Fatal(err)
	}
	if r := get(id); r.State != "" || !r.OK || r.Output != "built" || r.Duration != 1500*time.Millisecond || r.Args != `{"command":"make"}` {
		t.Errorf("a call that ended: %+v", r)
	}

	// The process of this host that ran a call is gone: interrupted.
	gone := begin("kali", deadPID(t), `{"command":"kill -9 $PPID"}`)
	if r := get(gone); r.State != tools.StateInterrupted {
		t.Errorf("a call whose gomcp died: state %q, want interrupted", r.State)
	}
	// Another host's process cannot be checked.
	other := begin("web01", os.Getpid(), `{"command":"uptime"}`)
	if r := get(other); r.State != tools.StateUnfinished {
		t.Errorf("another host's call: state %q, want unfinished", r.State)
	}

	// Calls that never finished count as failed.
	failed, err := st.Query(ctx, tools.AuditQuery{Failed: true, Contains: "PPID"})
	if err != nil || len(failed) != 1 || failed[0].ID != gone {
		t.Errorf("failed calls: %+v (%v)", failed, err)
	}
	failed, err = st.Query(ctx, tools.AuditQuery{Failed: true, Since: time.Now().Add(-time.Minute)})
	if err != nil || len(failed) != 2 {
		t.Errorf("failed calls: %+v (%v), want the 2 unfinished ones", failed, err)
	}

	if err := st.Finish(ctx, 1<<40, tools.CallRecord{OK: true}); err == nil {
		t.Error("finishing a record that does not exist succeeded")
	}
}

// A database at schema version 1, from before calls were recorded in two
// steps, is migrated, and its records count as finished. Without
// migrations (--audit-migrate=false) it is refused until it is migrated.
func TestMigrateFromVersion1(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(privateDir(t), "audit.db")
	if err := prepareSQLiteFile(path); err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	p, err := provider(goose.DialectSQLite3, "sqlite", sqlDB, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO tool_calls (started_at, duration_ms, host, tool, args, ok) VALUES (?, 5, 'kali', 'bash', '{"command":"ls"}', TRUE)`, time.Now().Add(-48*time.Hour).UTC()).Error; err != nil {
		t.Fatal(err)
	}
	sqlDB.Close()

	if st, err := Open(ctx, Options{Driver: "sqlite", DSN: path, NoMigrate: true}); err == nil {
		st.Close()
		t.Fatal("a database at version 1 was used without migrating it")
	} else if !strings.Contains(err.Error(), "version 1") || !strings.Contains(err.Error(), "gomcp audit migrate") {
		t.Errorf("error = %v", err)
	}

	st := open(t, Options{Driver: "sqlite", DSN: path, Host: "kali"})
	if applied, version, err := st.Migrated(ctx); err != nil || len(applied) != 3 || applied[0] != 2 || applied[1] != 3 || applied[2] != 4 || version != 4 {
		t.Errorf("migrating: applied %v, version %d (%v); want [2 3 4], 4", applied, version, err)
	}
	recs, err := st.Query(ctx, tools.AuditQuery{})
	if err != nil || len(recs) != 1 || recs[0].State != "" || !recs[0].Finished.IsZero() || !recs[0].OK || recs[0].Args != `{"command":"ls"}` {
		t.Errorf("a record from version 1: %+v (%v)", recs, err)
	}
	st.Close()

	// Migrated, it opens without migrating.
	st = open(t, Options{Driver: "sqlite", DSN: path, NoMigrate: true})
	if recs, err := st.Query(ctx, tools.AuditQuery{}); err != nil || len(recs) != 1 {
		t.Errorf("without migrating: %d records (%v)", len(recs), err)
	}
	if n, err := st.Prune(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("pruning the pre-migration result deleted %d: %v", n, err)
	}
}

// A new database is not set up without migrations, and is left as it was:
// no goose_db_version, which a host role would then own.
func TestNoMigrateNewDatabase(t *testing.T) {
	path := filepath.Join(privateDir(t), "audit.db")
	st, err := Open(context.Background(), Options{Driver: "sqlite", DSN: path, NoMigrate: true})
	if err == nil {
		st.Close()
		t.Fatal("a new database was used without migrating it")
	}
	if !strings.Contains(err.Error(), "gomcp audit migrate") || !strings.Contains(err.Error(), "version 0") {
		t.Errorf("error = %v", err)
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	var tables []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type = 'table'`).Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	if len(tables) != 0 {
		t.Errorf("checking the schema created tables %v", tables)
	}
}

// Queries go through connections that cannot write (audit_log is
// read-only).
func TestQueriesCannotWrite(t *testing.T) {
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(privateDir(t), "audit.db"), MaxOutput: -1, MaxArgs: -1})
	if err := st.Record(context.Background(), tools.CallRecord{Started: time.Now(), Host: "h", Tool: "bash", OK: true}); err != nil {
		t.Fatal(err)
	}
	if st.read == st.db {
		t.Fatal("SQLite queries share the writer's connection")
	}
	if err := st.read.Exec("DELETE FROM tool_calls").Error; err == nil {
		t.Error("the query connection deleted records")
	}
}

// A long search (a client-chosen contains, through audit_log) must not
// hold up the recording of other calls, and a query that runs out of
// time returns although SQLite cannot stop it.
func TestSlowSearchDoesNotBlockRecording(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	ctx := context.Background()
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(privateDir(t), "audit.db"), MaxOutput: -1, MaxArgs: -1, Host: "kali"})
	long := strings.Repeat("a", 256<<10)
	for i := 0; i < 8; i++ {
		if err := st.Record(ctx, tools.CallRecord{Started: time.Now(), Host: "kali", Tool: "read_file", Args: long}); err != nil {
			t.Fatal(err)
		}
	}
	search := func(ctx context.Context, n int) (time.Duration, error) {
		start := time.Now()
		_, err := st.Query(ctx, tools.AuditQuery{Contains: strings.Repeat("a", n) + "b"})
		return time.Since(start), err
	}
	// SQLite's LIKE costs about len(text) * len(pattern) here. Time a
	// short pattern, and make the searches long enough to last about 3 s
	// on this machine (also under the race detector).
	search(ctx, 1) // reads the rows into the cache
	unit, err := search(ctx, 32)
	if err != nil {
		t.Fatal(err)
	}
	n := max(64, int(32*(4*time.Second)/max(unit, time.Millisecond)))

	// The connections in use, the writer's and the readers'.
	inUse := func() int {
		n := 0
		for _, db := range []*gorm.DB{st.db, st.read} {
			sqlDB, _ := db.DB()
			n += sqlDB.Stats().InUse
		}
		return n
	}
	// Let the searches end before the store closes and the directory is
	// removed (Windows cannot delete a file that is still open). They last
	// about 3 s.
	t.Cleanup(func() {
		for inUse() > 0 {
			time.Sleep(20 * time.Millisecond)
		}
	})
	searched := make(chan time.Duration, 1)
	go func() {
		d, _ := search(context.Background(), n)
		searched <- d
	}()
	for deadline := time.Now().Add(10 * time.Second); inUse() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the search did not start")
		}
	}

	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	err = st.Record(rctx, tools.CallRecord{Started: time.Now(), Host: "kali", Tool: "bash", Args: `{"command":"id"}`, OK: true})
	took := time.Since(start)
	if err != nil {
		t.Fatalf("recording a call during a long search failed after %s: %v", took, err)
	}
	if took > 500*time.Millisecond {
		t.Errorf("recording a call during a long search took %s", took)
	}
	select {
	case d := <-searched:
		t.Fatalf("the search took only %s and ended before the record: the test proves nothing", d)
	default:
	}

	qctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if d, err := search(qctx, n); err == nil {
		t.Errorf("a query that ran out of time succeeded after %s", d)
	} else if d > time.Second {
		t.Errorf("a query that ran out of time returned after %s", d)
	}
	t.Logf("a %d-byte pattern: %s (32 bytes: %s)", n+1, <-searched, unit)
}

// TestHelperSleep is a process that lives until its stdin closes, for
// TestUnfinishedState.
func TestHelperSleep(t *testing.T) {
	if os.Getenv("GOMCP_TEST_HELPER_SLEEP") == "" {
		return
	}
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// A call without a result is running while the process that started it
// is there, interrupted once it is gone (also when a later process got
// its pid), and unfinished when that cannot be told.
func TestUnfinishedState(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(privateDir(t), "audit.db")
	st := open(t, Options{Driver: "sqlite", DSN: path, Host: "kali"})
	other := open(t, Options{Driver: "sqlite", DSN: path, Host: "kali"}) // as another process would
	state := func(s *Store, started time.Time, pid int) func() string {
		t.Helper()
		id, err := s.Begin(ctx, tools.CallRecord{Started: started, Host: "kali", Tool: "bash", Args: `{"command":"sleep 1d"}`, PID: pid})
		if err != nil {
			t.Fatal(err)
		}
		return func() string {
			t.Helper()
			recs, err := st.Query(ctx, tools.AuditQuery{ID: id})
			if err != nil || len(recs) != 1 {
				t.Fatalf("record %d: %+v (%v)", id, recs, err)
			}
			return recs[0].State
		}
	}
	check := func(what string, state func() string, want string) {
		t.Helper()
		if got := state(); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}

	me := os.Getpid()
	check("a call this process runs", state(st, time.Now(), me), tools.StateRunning)
	old := state(other, processStart.Add(-time.Hour), me)
	currentStore := state(other, time.Now(), me)
	check("a call in another store of this process", currentStore, tools.StateRunning)
	other.Close() // the uncompleted receipts no longer have an owner
	check("a call of an earlier process with this pid", old, tools.StateInterrupted)
	check("a call of this process that is not running", currentStore, tools.StateUnfinished)

	child := exec.Command(os.Args[0], "-test.run=^TestHelperSleep$")
	child.Env = append(os.Environ(), "GOMCP_TEST_HELPER_SLEEP=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer stdin.Close()
	pid := child.Process.Pid
	// Where the system tells when a process started, a process that
	// started after the call is not the one that ran it.
	reused := tools.StateInterrupted
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin" && runtime.GOOS != "freebsd" {
		reused = tools.StateUnfinished
	}
	current := state(st, time.Now(), pid)
	check("a live PID without per-call ownership", current, tools.StateUnfinished)
	check("a call of an earlier process with a pid in use", state(st, time.Now().Add(-time.Hour), pid), reused)
	stdin.Close()
	child.Wait()
	check("a call whose process ended", current, tools.StateInterrupted)

	if runtime.GOOS == "linux" {
		// A process that exited but was not reaped yet is gone too.
		zombie := exec.Command(os.Args[0], "-test.run=^$")
		if err := zombie.Start(); err != nil {
			t.Fatal(err)
		}
		defer zombie.Wait()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if alive, _, _ := processInfo(zombie.Process.Pid); !alive {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("a process that exited and was not reaped counts as alive")
			}
		}
	}
}

// A replacement can see the original worker's lock even when its local PID
// view disagrees (e.g. separate PID namespaces sharing a data volume).
func TestPruneRespectsLiveCallLock(t *testing.T) {
	ctx := t.Context()
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(privateDir(t), "audit.db"), Host: "guest"})
	row := toolCall{StartedAt: time.Now().Add(-time.Hour).UTC(), Host: "guest", PID: int64(deadPID(t))}
	if err := st.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		n, err := st.Prune(ctx, time.Minute)
		if err != nil || n != 0 {
			t.Fatalf("pruned unresolved receipt: %d, %v", n, err)
		}
		if state := get(t, st, row.ID).State; state != want {
			t.Fatalf("state = %q, want %q", state, want)
		}
	}
	check(tools.StateInterrupted) // receipt committed, activity lock not yet published
	lock, err := st.lockCall(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseActivity(lock)
	check(tools.StateRunning)
	releaseActivity(lock)
	check(tools.StateInterrupted) // the owner may still have a result to retry
	if err := st.Finish(ctx, row.ID, tools.CallRecord{OK: true}); err != nil {
		t.Fatalf("finishing preserved receipt: %v", err)
	}
}

// privateDir is a t.TempDir that gomcp accepts as a data or database
// directory: t.TempDir is group-writable under umask 002.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
