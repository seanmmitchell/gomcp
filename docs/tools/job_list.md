# `job_list`

Find jobs and the IDs needed to read or control them. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `state` | string | No | Only jobs in this state: running, exited, gone or unknown. Matched as a substring, case-insensitively. |
| `limit` | integer | No | Most jobs to list, newest first. Default: every retained job. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Lists jobs in the shared data directory across clients and sessions. The table includes ID,
state, age, time limit, working directory and command. The working directory and command
display control characters as escapes such as `\n` and `\t`. A running job shows the time left,
`due` or `none`. A finished job shows the configured duration or `none` and can show its exit
code. A title column appears when at least one listed job has a saved launch title.
The table includes a session column when relevant and an attach command for tmux jobs
whose pane ownership can be verified. An empty inventory returns `no background jobs` with a launch hint.

If the table exceeds the server output budget, the response lists as many complete
job IDs and states as fit, newest first. The last row can contain just the ID
if there is no room for its state.
An automatic early Bash handoff first appears here when the job is published.
An extension that waits for the foreground timeout can appear from launch,
even when the command later finishes inline.

The listing checks for overdue jobs before reading their state. An unknown state means gomcp
could not establish what happened to the job. Use [job_output](job_output.md) for retained output.

## Example arguments

```json
{}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
