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

Background logs have no size cap. `job_list` and `job_output` stream reads warn at 1 GiB.
A small output budget can omit the warning to preserve the offset and status.
Remove finished jobs with `job_kill` and `remove: true` to reclaim space.

Full stream and screen headers show the saved launch title when available, even if a caller
omits the title or supplies a different one. gomcp normalizes whitespace and escapes
control characters before clipping a long display title at 100 bytes on a UTF-8 boundary
and appending an omission marker. An ID alone
also works for jobs created before titles were supported.

Stream results include job state, the requested byte range, the next offset and terminal-cleaned
output. Each poll reads at most the newest `4 × max_bytes` raw bytes in the range. The regex
runs on that window before display clipping. CRLF becomes LF during terminal cleanup.
If Bash clipped output before handoff, pattern matching skips the omission
marker and the lines it cut. A match cannot span the gap.
Use `(?m)^ready$` to match line boundaries in the window. A stream read normally moves
the shared cursor to the observed end, including skipped bytes. A cancelled poll leaves
the cursor alone. Concurrent reads can overlap. To track a reader's own position, pass
the previous reply's `next offset` on its next call. An explicit offset also lets a reader
resume after an invalid saved cursor. To find a line outside the stream window, use
[wait_for](wait_for.md) with `job`, `pattern` and `existing: true`.

When a Unix pipe job records a terminating signal, the state shows the signal
and exit code. A compact state can show just the signal name.

A stream wait returns the output and job state even if its regex misses or the deadline
expires. When a positive wait runs out, the header reports `output wait expired` and the
wait duration alongside the observed job state. A job marked `running` continues with its
original deadline. Read the same ID again or use `job_kill` to stop it.
When the server budget would clip a stream header, a compact reply preserves the
state and reports `output wait expired` or `wait expired`. It can omit the title,
ID, duration, offsets, match details and some output. When only the status fits,
the cursor stays put. Poll again without `wait` or `wait_for` to make more room
for output. `timed out` means the execution limit was
reached. An `output incomplete` notice indicates an error recording the stream.
For a missed regex on a running job or one whose state is unknown, the full header says
`wait_for not matched yet`. Screen mode returns the current tmux pane
immediately and leaves the stream cursor unchanged. An unknown job, invalid regex or unavailable
pane produces a tool error.

## Example arguments

Use the ID of your own job in place of the sample ID.

```json
{"id":3,"title":"Build the project","offset":0,"max_bytes":4096}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
