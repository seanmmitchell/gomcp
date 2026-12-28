# `job_list`

Find jobs and the IDs needed to read or control them. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

A warning in the state column identifies logs of at least 1 GiB. There is no size cap.

A background pipe job can appear as finishing while its owner records the exit code.
Other processes retain the job during that interval.

Lists jobs in the shared data directory across clients and sessions. The table includes ID,
state, age, time limit, working directory and command. The working directory and command
display control characters as escapes such as `\n` and `\t`. A running job shows the time left,
`due` or `none`. A finished job shows the configured duration or `none` and can show its exit
code. A title column appears when at least one listed job has a saved launch title.
For Unix pipe jobs, a recorded terminating signal appears with the exit code.
Compact states can show just the signal name, such as `SIGTERM`.
The table includes a session column when relevant and an attach command for tmux jobs
whose pane ownership can be verified. An empty inventory returns `no background jobs` with a launch hint.

If the table exceeds the server output budget, the response lists as many complete
job IDs and states as fit, newest first. The last row can contain just the ID
if there is no room for its state. This compact list omits log size warnings.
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
