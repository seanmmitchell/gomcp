# `job_input`

Send text or terminal keys to a running job and read its reply. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | Yes | Positive ID of a running job. |
| `input` | string | No | Literal text to type. Enter follows it by default. |
| `no_enter` | boolean | No | Suppress Enter after text. Defaults to false. |
| `keys` | array of strings or null | No | Ordered list of key names to send after text, such as `Enter`, `Tab`, `Up` or `C-c`. |
| `wait` | integer | No | Seconds to wait for the reply. Defaults to 2, capped at 300. |
| `wait_for` | string | No | Regular expression that ends the reply wait when it matches. |
| `match_lead_and_tail_whitespace` | string or boolean | No | With `wait_for`, `"auto"` (default) accepts matches with or without the supplied outer whitespace. `true` requires that whitespace and `false` trims it from the query. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

For tmux jobs, `job_input` sends long text in UTF-8 chunks before Enter and named keys.
If a later chunk fails, earlier text may already have reached the job.

Text is sent first, followed by Enter unless suppressed, then any named keys. With keys alone
there is no automatic Enter. With only an ID, the tool sends Enter. The reply starts at the
end of the log observed before input is sent. Earlier unread bytes can therefore be
skipped. When the previous cursor is known, the reply identifies the gap and the offset
to request with `job_output`. The reply uses the same
terminal cleanup and regex matching as [job_output](job_output.md#result-and-behavior).
If the header says `output wait expired` or `wait expired`, check for a later reply
with `job_output` before sending input again. Compact replies can omit the title,
offsets and gap notice to make room for status and output.
For a prompt such as `build> `, set `match_lead_and_tail_whitespace` to `true` when the
trailing space is part of the prompt you need to see.

For pipe jobs, `job_input` refuses `C-d` while a write is pending. Retry after the job
reads its earlier input. Once stdin closes, later keys in the same call and subsequent
input are rejected. Use `job_kill` to signal a job after closing stdin.

The pipe backend needs its owning execution process and open stdin. It supports text and
Enter. On a pipe job, `C-d` closes stdin and `C-c` signals the process group on Unix.
On Windows, `C-c` requests forceful termination of the process tree. Other special keys
require tmux. Finished jobs, invalid keys, closed stdin or
an unverifiable job state can produce errors. Input may already have reached the program if a
later key fails. If a pipe write times out while stdin is full, the pending write can still
finish when the program reads. Check the job's output before resending the same input.

## Example arguments

Use the ID of your own job in place of the sample ID.

```json
{"id":3,"input":"status","wait":2}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
