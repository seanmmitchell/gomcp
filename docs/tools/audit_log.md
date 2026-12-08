# `audit_log`

Query recorded calls and retrieve the retained result of a particular call. Available in both session modes when the audit store and this tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | No | Look up one audit record by numeric ID. Omit to list matches. |
| `tool` | string | No | Restrict the list to calls of this tool. |
| `since` | string | No | Look back this far from the current query, such as `30m`, `24h` or `7d` (default). |
| `failed` | boolean | No | Include only failed or unfinished calls. Defaults to false. |
| `contains` | string | No | Substring in arguments, errors or output. Maximum 512 bytes. Requires access to audit details. |
| `host` | string | No | Filter by recorded hostname. Other hosts in a shared store require `--audit-log-all-hosts`. |
| `in_session` | string | No | Filter by the session recorded on a call. This can differ from the caller's own `session`. |
| `limit` | integer | No | Maximum rows per page. Defaults to 50, capped at 1,000. |
| `before_id` | integer or null | No | Exclusive positive ID cursor returned by the previous page. Keep the filters. Incompatible with `id`. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

List results are newest first. A footer gives an exclusive cursor when older matches remain.
If a whole row exceeds the output budget, the result can consist of record IDs alone. Use
`id` to read a single record, including retained output and errors where permitted. Failed-call
searches include unfinished receipts.

An unknown record ID, disallowed host, invalid cursor or unavailable text search produces an
error. Servers without `bash` redact sensitive arguments, output and errors unless
`--audit-log-details` is enabled. Shared PostgreSQL stores default to the current host.

## Example arguments

```json
{"tool":"read_file","since":"24h","limit":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
