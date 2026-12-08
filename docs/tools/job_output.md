# `job_output`

Read a job's output stream or capture its visible terminal. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | Yes | Positive job ID returned at launch or listed by `job_list`. |
| `offset` | integer or null | No | Byte offset. Omit or pass null to continue from the job's saved read position. Zero rereads from the start. |
| `wait` | integer | No | Maximum seconds to wait. Returns immediately by default, or waits 30 seconds by default with `wait_for`. Capped at 300 seconds. |
| `wait_for` | string | No | Regular expression to match against new, terminal-cleaned output. |
| `screen` | boolean | No | Return the visible pane of a tmux job. Defaults to false. |
| `max_bytes` | integer | No | Maximum returned output bytes. Defaults to the server output limit and cannot raise it. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Stream results include job state, byte range, next offset and terminal-cleaned output. A read
normally advances the shared job cursor. Explicit offsets allow rereads, including after an
unreadable cursor. A bounded response can skip or clip bytes. Use the header to locate them.

A regex wait can return with the pattern still unmatched at its deadline. An unknown job,
invalid regex or unavailable tmux pane is an error. Screen mode captures the current pane
without advancing the stream cursor.

## Example arguments

Use the ID of your own job in place of the sample ID.

```json
{"id":3,"offset":0,"max_bytes":4096}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
