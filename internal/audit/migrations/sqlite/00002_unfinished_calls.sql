-- +goose Up
-- A call is recorded when it starts (finished false) and completed when it
-- ends; pid is the gomcp process that ran it. Earlier rows are complete.
ALTER TABLE tool_calls ADD COLUMN finished BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE tool_calls ADD COLUMN pid INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE tool_calls DROP COLUMN pid;
ALTER TABLE tool_calls DROP COLUMN finished;
