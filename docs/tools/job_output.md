# `job_output`

Read a job's output stream or capture its visible terminal. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | Yes | Positive job ID returned at launch or listed by `job_list`. |
| `title` | string | No | Repeat the launch title so clients can identify a pending read. For an untitled job, a title supplied here labels only this response. |
| `offset` | integer or null | No | Byte offset. Omit or pass null to continue from the job's saved read position. Zero includes the full log in the requested range, subject to the stream window below. |
| `wait` | integer | No | Maximum seconds to wait. Returns immediately by default, or waits 30 seconds by default with `wait_for`. Capped at 300 seconds. |
| `wait_for` | string | No | Regular expression to match against new, terminal-cleaned output. |
| `match_lead_and_tail_whitespace` | string or boolean | No | With `wait_for`, `"auto"` (default) accepts matches with or without the supplied outer whitespace. `true` requires that whitespace and `false` trims it from the query. |
| `screen` | boolean | No | Return the visible pane of a tmux job. Defaults to false. |
| `max_bytes` | integer | No | Content budget for stream output. Defaults to the server output budget and cannot raise it. Screen capture uses only the server budget. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Both stream and screen headers show the saved launch title when available, even if a caller
omits the title or supplies a different one. gomcp collapses whitespace in a title to
single spaces and clips long titles after 100 bytes with an omission marker. An ID alone
also works for jobs created before titles were supported.

Stream results include job state, the requested byte range, the next offset and terminal-cleaned
output. Each poll reads at most the newest `4 × max_bytes` raw bytes in the range. The regex
runs on that window before display clipping. CRLF becomes LF during terminal cleanup.
Use `(?m)^ready$` to match a whole line anywhere in the window. A successful read advances
the shared cursor to the observed end, even if bytes were skipped. An explicit offset can
reread output within the window. To look for a historical line,
use [wait_for](wait_for.md) with `job`, `pattern` and `existing: true`.

A regex wait can reach its deadline without a match. Screen mode returns the current tmux pane
immediately and leaves the stream cursor unchanged. An unknown job, invalid regex or unavailable
pane produces a tool error.

## Example arguments

Use the ID of your own job in place of the sample ID.

```json
{"id":3,"title":"Build the project","offset":0,"max_bytes":4096}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
