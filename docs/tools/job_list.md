# `job_list`

Find jobs and the IDs needed to read or control them. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Lists jobs in the shared data directory across clients and sessions. The table includes ID,
state, age, deadline, working directory and command. It adds a session column when relevant
and an attach command for tmux jobs whose pane ownership can be verified. Finished jobs can
show their exit code. An empty inventory returns `no background jobs` with a launch hint.

The listing checks for overdue jobs before reading their state. An unknown state means gomcp
could not establish what happened to the job. Use [job_output](job_output.md) for retained output.

## Example arguments

```json
{}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
