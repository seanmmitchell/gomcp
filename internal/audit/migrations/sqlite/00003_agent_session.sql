-- +goose Up
-- The gomcp session (session_start, stateful mode) a call was made in;
-- empty for calls without one. No index: building one on a large shared
-- table would hold up every host's writes while this migration runs.
ALTER TABLE tool_calls ADD COLUMN agent_session TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tool_calls DROP COLUMN agent_session;
