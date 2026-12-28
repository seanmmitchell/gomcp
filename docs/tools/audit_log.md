# `audit_log`

Query recorded calls and retrieve the retained result of a particular call. Available in both session modes when the audit store and this tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | No | Look up one audit record by numeric ID. Omit to list matches. |
| `tool` | string | No | Match calls of this tool, including on ID lookups. |
| `since` | string | No | Look back this far from the current query, such as `30m`, `24h` or `7d` (default). |
| `failed` | boolean | No | Include only failed or unfinished calls. Defaults to false. |
| `contains` | string | No | Substring in arguments, errors or output. Maximum 512 bytes. Requires access to audit details. |
| `host` | string | No | Filter by recorded hostname. Other hosts in a shared store require `--audit-log-all-hosts`. |
| `in_session` | string | No | Filter by the session recorded on a call. This can differ from the caller's own `session`. |
| `limit` | integer | No | Maximum rows per page. Defaults to 50, capped at 1,000. |
| `before_id` | integer or null | No | Exclusive positive ID cursor returned by the previous page. Keep the filters. Incompatible with `id`. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

With auditing enabled, gomcp records calls refused during shutdown even when the tool
would normally run in the call worker.

List results are ordered by descending record ID. Repeat the same filters with the footer's
`before_id` to continue. Each page evaluates `since` relative to its request time. A record can
age out or finish between pages. If a row exceeds the output budget, the tool can return just
its ID and, if more matches remain, the next cursor. If even that reply exceeds
`--max-output`, the tool returns an error.

An `id` lookup ignores `since` and `limit`. The host, tool, session, failure and text filters
still apply. A filtered-out record produces the same error as a missing one. Failed-call
searches include unfinished receipts and calls rejected before dispatch. A rejected call
records the requested tool name and a reason (`unknown tool` or `invalid tool arguments`).
Its arguments and the SDK validation message are omitted. In stateful mode, the record
includes the session ID only if the arguments contain one unambiguous, well-formed
top-level `session` field.

If a worker times out waiting for activity cleanup, other processes may see its
call as `UNFINISHED` until the result is recorded. The worker still sees it as running.

If a worker exits before recording a result, its unfinished receipt remains searchable
even after the audit store removes the abandoned activity file. A late result can
still complete the receipt.

An unknown record ID, disallowed host, invalid cursor or unavailable text search produces an
error. Servers without `bash` redact sensitive arguments, output and errors unless
`--audit-log-details` is enabled. On a shared PostgreSQL store, queries (including ID
lookups) are restricted to the current hostname by default. With `--audit-log-all-hosts`,
omitting `host` searches every host visible to the database role. A local SQLite store
also includes calls made under the machine's previous hostnames.

## Example arguments

```json
{"tool":"read_file","since":"24h","limit":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
