package audit

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

// hookResults runs hook before each write of a result to st (Finish and
// its retries); the write fails with the error hook returns.
func hookResults(t *testing.T, st *Store, hook func() error) {
	t.Helper()
	err := st.db.Callback().Update().Before("gorm:update").Register("test:results", func(db *gorm.DB) {
		if err := hook(); err != nil {
			db.AddError(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// setRetries sets the pauses between the retries of results for a test.
// Call it before opening the stores, so their Close runs first.
func setRetries(t *testing.T, first, longest time.Duration) {
	t.Helper()
	f, l := retryFirst, retryMax
	retryFirst, retryMax = first, longest
	t.Cleanup(func() { retryFirst, retryMax = f, l })
}

// keptStores opens a store that records the calls of host kali, logging
// to logs, and another store on the same file, as another gomcp process
// would.
func keptStores(t *testing.T, logs *bytes.Buffer) (st, other *Store) {
	t.Helper()
	path := filepath.Join(privateDir(t), "audit.db")
	st = open(t, Options{Driver: "sqlite", DSN: path, Host: "kali", MaxOutput: -1, MaxArgs: -1, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	other = open(t, Options{Driver: "sqlite", DSN: path, Host: "kali"})
	return st, other
}

// get returns record id as st shows it.
func get(t *testing.T, st *Store, id int64) tools.CallRecord {
	t.Helper()
	recs, err := st.Query(context.Background(), tools.AuditQuery{ID: id})
	if err != nil || len(recs) != 1 {
		t.Fatalf("record %d: %+v (%v)", id, recs, err)
	}
	return recs[0]
}

// beginCall records the start of a call of this process.
func beginCall(t *testing.T, st *Store, command string) int64 {
	t.Helper()
	id, err := st.Begin(context.Background(), tools.CallRecord{Started: time.Now(), Host: "kali", Tool: "bash", Args: `{"command":"` + command + `"}`, PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A successful completion can enter the retry queue after SQL selected an
// unfinished call as failed. Its place on the page belongs to the next match.
func TestFailedPageFillsAfterConcurrentCompletion(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	st, _ := keptStores(t, &bytes.Buffer{})
	oldest := beginCall(t, st, "oldest")
	middle := beginCall(t, st, "middle")
	newest := beginCall(t, st, "newest")
	var once sync.Once
	if err := st.read.Callback().Query().After("gorm:query").Register("test:complete-after-query", func(db *gorm.DB) {
		once.Do(func() {
			st.keep(keptResult{id: newest, tool: "bash", res: result{ok: true, finishedAt: time.Now()}})
		})
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Query(t.Context(), tools.AuditQuery{Tool: "bash", Failed: true, Limit: 2})
	if err != nil || len(rows) != 2 || rows[0].ID != middle || rows[1].ID != oldest {
		t.Fatalf("failed page = %+v (%v), want IDs %d and %d", rows, err, middle, oldest)
	}
}

// A result the database did not take when the call ended is stored by a
// later try, with the real outcome of the call.
func TestFinishRetried(t *testing.T) {
	setRetries(t, 10*time.Millisecond, 40*time.Millisecond)
	var logs bytes.Buffer
	st, other := keptStores(t, &logs)
	var failures atomic.Int32
	failures.Store(4) // Finish's and three retries
	hookResults(t, st, func() error {
		if failures.Add(-1) >= 0 {
			return errors.New("database is locked")
		}
		return nil
	})

	id := beginCall(t, st, "make")
	err := st.Finish(context.Background(), id, tools.CallRecord{Tool: "bash", Duration: 1500 * time.Millisecond, Error: "exit status 2", Output: "make: *** [all] Error 2"})
	if err == nil || !strings.Contains(err.Error(), "database is locked") || !strings.Contains(err.Error(), "kept") {
		t.Errorf("Finish with the database locked: %v", err)
	}
	var r tools.CallRecord
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if r = get(t, other, id); r.State == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the result was not stored: %+v (%d failures left)", r, failures.Load())
		}
	}
	if r.OK || r.Error != "exit status 2" || r.Output != "make: *** [all] Error 2" || r.Duration != 1500*time.Millisecond {
		t.Errorf("the stored record: %+v", r)
	}
	if n := failures.Load(); n != -1 {
		t.Errorf("failures left: %d, want -1 (four writes that failed, then one that worked)", n)
	}
	st.Close()
	if !strings.Contains(logs.String(), "stored the result of a call after trying again") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// Stopping one drain waiter must not cancel the background retry that
// owns the results. A later waiter can still drain them all.
func TestWaitForResultsAfterCanceledWait(t *testing.T) {
	setRetries(t, 10*time.Millisecond, 20*time.Millisecond)
	var logs bytes.Buffer
	worker, observer := keptStores(t, &logs)
	var recovering atomic.Bool
	retrying := make(chan struct{})
	firstRetry := sync.OnceFunc(func() { close(retrying) })
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	hookResults(t, worker, func() error {
		if !recovering.Load() {
			return errors.New("audit unavailable")
		}
		firstRetry()
		<-release
		return nil
	})

	results := []tools.CallRecord{{Tool: "wait_for", OK: true, Output: "ready"}, {Tool: "wait_for", Error: "timed out"}}
	var ids []int64
	for _, result := range results {
		id, err := worker.Begin(t.Context(), tools.CallRecord{Started: time.Now(), Host: "kali", PID: os.Getpid(), Tool: result.Tool})
		if err != nil {
			t.Fatal(err)
		}
		if err := worker.Finish(t.Context(), id, result); err == nil {
			t.Fatal("completion succeeded while the database was unavailable")
		}
		ids = append(ids, id)
	}
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	recovering.Store(true)
	select {
	case <-retrying:
	case <-ctx.Done():
		t.Fatal("retry did not start")
	}
	wait, cancel := context.WithCancel(ctx)
	returned := make(chan struct{})
	go func() { worker.WaitForResults(wait); close(returned) }()
	cancel()
	select {
	case <-returned:
	case <-ctx.Done():
		t.Fatal("canceling a drain waiter left it blocked on the database")
	}
	for _, id := range ids {
		if r := get(t, observer, id); r.State == "" {
			t.Fatalf("receipt %d finished while its retry was blocked", id)
		}
	}
	unblock()
	worker.WaitForResults(ctx)
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		r := get(t, observer, id)
		if r.State != "" || r.OK != results[i].OK || r.Output != results[i].Output || r.Error != results[i].Error {
			t.Fatalf("drained receipt %d: %+v, want %+v", id, r, results[i])
		}
	}
}

func TestRetentionAndActivityDuringCompletionFailure(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	var logs bytes.Buffer
	worker, front := keptStores(t, &logs)
	exerciseRetentionDuringCompletionFailure(t, worker, front)
}

func exerciseRetentionDuringCompletionFailure(t *testing.T, worker, front *Store) {
	t.Helper()
	ctx := t.Context()
	start := time.Now()
	id, err := worker.Begin(ctx, tools.CallRecord{Started: start, Host: "kali", PID: os.Getpid(), Tool: "wait_for"})
	if err != nil {
		t.Fatal(err)
	}
	checkPrune := func() {
		t.Helper()
		if n, err := front.Prune(ctx, 20*time.Millisecond); n != 0 || err != nil {
			t.Fatalf("pruning an outstanding or freshly completed call: deleted %d, %v", n, err)
		}
	}
	checkActivity := func(calls, unknown int) {
		t.Helper()
		a, err := front.Activity(ctx)
		if err != nil || a.Calls != calls || a.Processes != calls || a.Unverified != unknown {
			t.Fatalf("calls=%d, unverified=%d: %+v, %v", calls, unknown, a, err)
		}
	}
	time.Sleep(40 * time.Millisecond)
	checkPrune()
	checkActivity(1, 0)
	var down atomic.Bool
	down.Store(true)
	hookResults(t, worker, func() error {
		if down.Load() {
			return errors.New("temporary completion failure")
		}
		return nil
	})
	// The retry must persist the original wall time, even when it differs
	// from the tool runtime or the time of the retry.
	finished := time.Now().Add(-15 * time.Minute).UTC().Truncate(time.Microsecond)
	if err := worker.Finish(ctx, id, tools.CallRecord{Finished: finished, Duration: time.Millisecond, OK: true, Output: "original result"}); err == nil {
		t.Fatal("completion unexpectedly succeeded")
	}
	// The owner process is still live while its result awaits a retry.
	checkActivity(0, 1)
	if r := get(t, worker, id); !r.Finished.Equal(finished) {
		t.Fatalf("queued completion time = %v, want %v", r.Finished, finished)
	}
	checkPrune()
	down.Store(false)
	if err := worker.storeKept(ctx); err != nil {
		t.Fatal(err)
	}
	longStart := time.Now().Add(-48 * time.Hour)
	// A queued call can start long before its handler runs.
	if err := worker.Record(ctx, tools.CallRecord{Started: longStart, Finished: time.Now(), Duration: time.Millisecond, Host: "kali", Tool: "bash", OK: true}); err != nil {
		t.Fatal(err)
	}
	if n, err := front.Prune(ctx, time.Hour); n != 0 || err != nil {
		t.Fatalf("pruned a recently completed result: %d, %v", n, err)
	}
	if r := get(t, front, id); r.State != "" || r.Output != "original result" || !r.Finished.Equal(finished) {
		t.Fatalf("recovered receipt: %+v", r)
	}
	if n, err := front.Prune(ctx, 10*time.Minute); n != 1 || err != nil {
		t.Fatalf("expected only the retried result to have expired, deleted %d: %v", n, err)
	}

	// A host with an older binary can write such rows after migration.
	for _, runtime := range []time.Duration{time.Second, 48 * time.Hour} {
		row := toolCall{StartedAt: longStart.UTC(), DurationMs: runtime.Milliseconds(), Finished: true, Host: "kali", Tool: "bash"}
		if err := worker.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if n, err := front.Prune(ctx, time.Hour); n != 1 || err != nil {
		t.Fatalf("legacy retention deleted %d: %v", n, err)
	}
}

// Close stores the results that wait to be stored. Until then the process
// that ran the call shows its result.
func TestCloseStoresKeptResults(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	var logs bytes.Buffer
	st, other := keptStores(t, &logs)
	var down atomic.Bool
	down.Store(true)
	hookResults(t, st, func() error {
		if down.Load() {
			return errors.New("connection refused")
		}
		return nil
	})

	id := beginCall(t, st, "make")
	if err := st.Finish(context.Background(), id, tools.CallRecord{Tool: "bash", Duration: time.Second, OK: true, Output: "built"}); err == nil {
		t.Fatal("Finish with the database down succeeded")
	}
	if r := get(t, st, id); r.State != "" || !r.OK || r.Output != "built" || r.Duration != time.Second {
		t.Errorf("the call in the process that ran it: %+v", r)
	}
	if recs, err := st.Query(context.Background(), tools.AuditQuery{Failed: true}); err != nil || len(recs) != 0 {
		t.Errorf("failed calls: %+v (%v)", recs, err)
	}
	if r := get(t, other, id); r.State == "" {
		t.Errorf("the call in another process: %+v, want no result yet", r)
	}

	down.Store(false)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if r := get(t, other, id); r.State != "" || !r.OK || r.Output != "built" || r.Duration != time.Second {
		t.Errorf("after Close: %+v", r)
	}
	if strings.Contains(logs.String(), "could not be stored") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// While Finish writes a result, the process that ran the call shows it as
// running, not as unfinished; then with its result, stored or kept.
func TestRunningWhileFinishing(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	var logs bytes.Buffer
	st, _ := keptStores(t, &logs)
	var (
		id     atomic.Int64
		down   atomic.Bool
		during []string
	)
	hookResults(t, st, func() error {
		if id := id.Swap(0); id != 0 { // Finish's write, not Close's
			during = append(during, get(t, st, id).State)
		}
		if down.Load() {
			return errors.New("database is locked")
		}
		return nil
	})

	ctx := context.Background()
	stored := beginCall(t, st, "make")
	id.Store(stored)
	if err := st.Finish(ctx, stored, tools.CallRecord{Tool: "bash", OK: true, Output: "built"}); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	kept := beginCall(t, st, "make check")
	id.Store(kept)
	if err := st.Finish(ctx, kept, tools.CallRecord{Tool: "bash", Error: "exit status 2"}); err == nil {
		t.Fatal("Finish with the database locked succeeded")
	}
	if !slices.Equal(during, []string{tools.StateRunning, tools.StateRunning}) {
		t.Errorf("states while the results were written: %q, want running", during)
	}
	if r := get(t, st, stored); r.State != "" || !r.OK || r.Output != "built" {
		t.Errorf("a call whose result was stored: %+v", r)
	}
	if r := get(t, st, kept); r.State != "" || r.OK || r.Error != "exit status 2" {
		t.Errorf("a call whose result was kept: %+v", r)
	}
}

// In the process that ran them, the calls whose results wait to be stored
// are searched by those results, and the limit counts only the calls a
// search lets through.
func TestQueryKeptResults(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	var logs bytes.Buffer
	st, _ := keptStores(t, &logs)
	hookResults(t, st, func() error { return errors.New("connection refused") })
	ctx := context.Background()
	if err := st.Record(ctx, tools.CallRecord{Started: time.Now(), Host: "kali", Tool: "bash", Args: `{"command":"false"}`, Error: "exit status 1"}); err != nil {
		t.Fatal(err)
	}
	failed := beginCall(t, st, "make check")
	st.Finish(ctx, failed, tools.CallRecord{Tool: "bash", Error: "exit status 2", Output: "FAIL: TestKept"})
	built := make([]int64, 3)
	for i := range built {
		built[i] = beginCall(t, st, "make "+strconv.Itoa(i))
		st.Finish(ctx, built[i], tools.CallRecord{Tool: "bash", OK: true, Output: "Built target " + strconv.Itoa(i)})
	}

	ids := func(q tools.AuditQuery) []int64 {
		t.Helper()
		recs, err := st.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, r := range recs {
			ids = append(ids, r.ID)
		}
		return ids
	}
	if got := ids(tools.AuditQuery{Failed: true, Limit: 2}); len(got) != 2 || got[0] != failed {
		t.Errorf("the last 2 failed calls: %v, want %d and the call of false", got, failed)
	}
	if got := ids(tools.AuditQuery{Contains: "built TARGET 1"}); !slices.Equal(got, built[1:2]) {
		t.Errorf("calls with built target 1 in them: %v, want %v", got, built[1:2])
	}
	if got := ids(tools.AuditQuery{Contains: "exit status 2", Failed: true}); !slices.Equal(got, []int64{failed}) {
		t.Errorf("failed calls with exit status 2: %v, want %d", got, failed)
	}
	if got := ids(tools.AuditQuery{Contains: "built", Failed: true}); len(got) != 0 {
		t.Errorf("failed calls with built in them: %v, want none", got)
	}
}

// At most maxKept results wait to be stored: past that the oldest is
// dropped, with an error in the log.
func TestKeptResultsBound(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	defer func(n int) { maxKept = n }(maxKept)
	maxKept = 2
	var logs bytes.Buffer
	st, other := keptStores(t, &logs)
	var down atomic.Bool
	down.Store(true)
	hookResults(t, st, func() error {
		if down.Load() {
			return errors.New("connection refused")
		}
		return nil
	})

	var ids []int64
	for i := range 3 {
		id := beginCall(t, st, "echo "+strconv.Itoa(i))
		ids = append(ids, id)
		for range 2 { // as the tools try twice
			if err := st.Finish(context.Background(), id, tools.CallRecord{Tool: "bash", OK: true, Output: strconv.Itoa(i)}); err == nil {
				t.Fatal("Finish with the database down succeeded")
			}
		}
	}
	st.mu.Lock()
	kept := len(st.kept)
	st.mu.Unlock()
	if kept != 2 {
		t.Errorf("%d results kept, want 2", kept)
	}
	if r := get(t, st, ids[0]); r.State != tools.StateUnfinished {
		t.Errorf("the dropped result: %+v, want unfinished", r)
	}

	down.Store(false)
	st.Close()
	if r := get(t, other, ids[0]); r.State == "" {
		t.Errorf("the dropped result was stored: %+v", r)
	}
	for i, id := range ids[1:] {
		if r := get(t, other, id); r.State != "" || !r.OK || r.Output != strconv.Itoa(i+1) {
			t.Errorf("record %d: %+v", id, r)
		}
	}
	l := logs.String()
	if strings.Count(l, "level=ERROR msg=\"audit: too many call results wait to be stored; dropping the oldest") != 1 || !strings.Contains(l, "record="+strconv.FormatInt(ids[0], 10)) {
		t.Errorf("log:\n%s", l)
	}
}

// Close gives up on a database that does not answer, after closeTimeout,
// and says which results were not stored, at the error level: a log that
// shows only errors keeps it too.
func TestCloseDoesNotHang(t *testing.T) {
	setRetries(t, time.Hour, time.Hour)
	defer func(d time.Duration) { closeTimeout = d }(closeTimeout)
	closeTimeout = 200 * time.Millisecond
	var logs bytes.Buffer
	st, _ := keptStores(t, &logs)
	var hang atomic.Bool
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hookResults(t, st, func() error {
		if hang.Load() {
			<-release // as SQLite waits for a lock, whatever the context
		}
		return errors.New("database is locked")
	})

	id := beginCall(t, st, "make")
	if err := st.Finish(context.Background(), id, tools.CallRecord{Tool: "bash", OK: true}); err == nil {
		t.Fatal("Finish with the database locked succeeded")
	}
	hang.Store(true)
	start := time.Now()
	st.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Close took %s", took)
	}
	l := logs.String()
	if !strings.Contains(l, "level=ERROR msg=\"audit: the results of these calls could not be stored") || !strings.Contains(l, "records=["+strconv.FormatInt(id, 10)+"]") {
		t.Errorf("log:\n%s", l)
	}
}
