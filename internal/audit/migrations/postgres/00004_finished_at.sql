-- +goose Up
-- NULL for outstanding receipts and results recorded before schema version 4.
ALTER TABLE tool_calls ADD COLUMN finished_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE tool_calls DROP COLUMN finished_at;
