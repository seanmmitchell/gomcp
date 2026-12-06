-- +goose Up
CREATE TABLE tool_calls (
    id           BIGSERIAL   PRIMARY KEY,
    started_at   TIMESTAMPTZ NOT NULL,
    duration_ms  BIGINT      NOT NULL,
    host         TEXT        NOT NULL DEFAULT '',
    tool         TEXT        NOT NULL,
    args         TEXT        NOT NULL DEFAULT '',
    ok           BOOLEAN     NOT NULL,
    error        TEXT        NOT NULL DEFAULT '',
    output       TEXT        NOT NULL DEFAULT '',
    output_bytes BIGINT      NOT NULL DEFAULT 0,
    client       TEXT        NOT NULL DEFAULT '',
    session_id   TEXT        NOT NULL DEFAULT '',
    remote_addr  TEXT        NOT NULL DEFAULT '',
    transport    TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX tool_calls_started_at ON tool_calls (started_at);
CREATE INDEX tool_calls_tool ON tool_calls (tool, started_at);
CREATE INDEX tool_calls_host ON tool_calls (host, started_at);

-- +goose Down
DROP TABLE tool_calls;
