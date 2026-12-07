-- +goose Up
-- NULL for outstanding receipts and results recorded before schema version 4.
ALTER TABLE tool_calls ADD COLUMN finished_at TIMESTAMPTZ;

CREATE INDEX tool_calls_finished_at ON tool_calls (host, finished_at) WHERE finished_at IS NOT NULL;

-- +goose Down
DROP INDEX tool_calls_finished_at;
ALTER TABLE tool_calls DROP COLUMN finished_at;
