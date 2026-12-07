package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func workerTestDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "audit.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// An exclusive lock prevents the worker from enabling WAL on a new connection.
// SQLite negotiates this before GORM gets to its context-aware Ping.
func TestWorkerAuditOpenDeadline(t *testing.T) {
	dir := privateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "audit.db"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	db := workerTestDB(t, dir)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	w := newWorkerAudit(state{auditDB: "sqlite", dataDir: dir}, 0, slog.Default())
	defer w.close()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := w.open(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("opening a locked database: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("audit open took %v with a 150 ms deadline", elapsed)
	}
}

func TestWorkerStartsDuringAuditOutage(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	for _, required := range []bool{false, true} {
		t.Run("required="+strconv.FormatBool(required), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			dir, work := privateDir(t), privateDir(t)
			front, _ := restartClient(t, ctx, "--data-dir", dir, "--audit-required="+strconv.FormatBool(required))
			db := workerTestDB(t, dir)
			// The transport already opened the store. Its new worker cannot
			// open it until the migration table is available again.
			if _, err := db.ExecContext(ctx, "ALTER TABLE goose_db_version RENAME TO unavailable"); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(work, "result")
			params := &mcp.CallToolParams{Name: "write_file", Arguments: map[string]any{"path": dest, "content": "ran once"}}
			result, err := front.CallTool(ctx, params)
			if err != nil || len(result.Content) == 0 || result.IsError != required {
				t.Fatalf("call while audit unavailable: %+v, %v", result, err)
			}
			content, err := os.ReadFile(dest)
			if required {
				if !os.IsNotExist(err) || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "not run") {
					t.Fatalf("required audit: file=%q, err=%v, result=%+v", content, err, result.Content)
				}
			} else if err != nil || string(content) != "ran once" {
				t.Fatalf("optional audit: file=%q, err=%v", content, err)
			}
			if _, err := db.ExecContext(ctx, "ALTER TABLE unavailable RENAME TO goose_db_version"); err != nil {
				t.Fatal(err)
			}
			restartCall(t, ctx, front, "list_directory", map[string]any{"path": work})
			var n int
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE tool='list_directory' AND finished AND ok").Scan(&n); err != nil || n != 1 {
				t.Fatalf("recorded calls after recovery: %d, %v", n, err)
			}
		})
	}
}

func TestWorkerRetriesResultAfterTransportDies(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	dir := privateDir(t)
	front, proc := restartClient(t, ctx, "--data-dir", dir)
	db := workerTestDB(t, dir)
	// Keep the receipt writable except for result updates. RAISE(FAIL)
	// preserves the trigger's counter so we can observe the actual retries.
	for _, stmt := range []string{
		"CREATE TABLE attempts (id INTEGER)",
		`CREATE TRIGGER hold_result BEFORE UPDATE OF finished ON tool_calls WHEN OLD.tool='wait_for'
		 BEGIN INSERT INTO attempts VALUES (OLD.id); SELECT RAISE(FAIL,'temporarily unavailable'); END`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	release := filepath.Join(privateDir(t), "release")
	defer func() {
		_, _ = db.Exec("DROP TRIGGER IF EXISTS hold_result")
		_ = os.WriteFile(release, nil, 0600)
	}()
	go func() {
		_, _ = front.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"file": release, "timeout": 25}})
	}()
	var id int64
	untilRestart(t, func() bool {
		return db.QueryRowContext(ctx, "SELECT id FROM tool_calls WHERE tool='wait_for' AND NOT finished").Scan(&id) == nil
	})
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Two immediate writes plus at least one retry, all with no transport.
	untilRestart(t, func() bool {
		var n int
		return db.QueryRowContext(ctx, "SELECT count(*) FROM attempts WHERE id=?", id).Scan(&n) == nil && n >= 3
	})
	if _, err := db.ExecContext(ctx, "DROP TRIGGER hold_result"); err != nil {
		t.Fatal(err)
	}
	untilRestart(t, func() bool {
		var out string
		return db.QueryRowContext(ctx, "SELECT output FROM tool_calls WHERE id=? AND finished AND ok", id).Scan(&out) == nil && strings.Contains(out, ": yes")
	})
}
