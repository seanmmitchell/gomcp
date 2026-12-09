package main

import (
	"context"
	"log/slog"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

// A worker can start after the transport has opened the database and while
// it is down. Open it under the same deadline and policy as recording a call.
// Once open, all calls share the store, including its completion retry queue.
type workerAudit struct {
	settings  state
	maxOutput int
	log       *slog.Logger
	gate      chan struct{}
	db        *audit.Store
}

func newWorkerAudit(settings state, maxOutput int, log *slog.Logger) *workerAudit {
	return &workerAudit{settings: settings, maxOutput: maxOutput, log: log, gate: make(chan struct{}, 1)}
}

func (w *workerAudit) open(ctx context.Context) (*audit.Store, error) {
	select {
	case w.gate <- struct{}{}:
		defer func() { <-w.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.db == nil {
		db, err := openAudit(ctx, w.settings, w.maxOutput, w.log)
		if err != nil {
			return nil, err
		}
		w.db = db
	}
	return w.db, nil
}

func (w *workerAudit) Begin(ctx context.Context, c tools.CallRecord) (int64, error) {
	db, err := w.open(ctx)
	if err != nil {
		return 0, err
	}
	return db.Begin(ctx, c)
}

func (w *workerAudit) Finish(ctx context.Context, id int64, c tools.CallRecord) error {
	// A successful Begin already opened the shared store for this call.
	return w.db.Finish(ctx, id, c)
}

func (w *workerAudit) Record(ctx context.Context, c tools.CallRecord) error {
	db, err := w.open(ctx)
	if err != nil {
		return err
	}
	return db.Record(ctx, c)
}

func (w *workerAudit) Query(ctx context.Context, q tools.AuditQuery) ([]tools.CallRecord, error) {
	db, err := w.open(ctx)
	if err != nil {
		return nil, err
	}
	return db.Query(ctx, q)
}

func (w *workerAudit) Activity(ctx context.Context) (tools.Activity, error) {
	db, err := w.open(ctx)
	if err != nil {
		return tools.Activity{}, err
	}
	return db.Activity(ctx)
}

func (w *workerAudit) Shared() bool { return w.settings.auditDB == "postgres" }

// The worker closes its store after all accepted calls have returned.
func (w *workerAudit) close() {
	if w.db != nil {
		w.db.Close()
	}
}
