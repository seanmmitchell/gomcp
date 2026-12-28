# `job_kill`

Signal a job's process group and optionally discard the job record. Available when `bash` and this job tool are enabled.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | integer | Yes | Positive ID from `job_list` or a job launch. |
| `signal` | string | No | One of `INT`, `TERM` (default), `KILL`, `HUP`, `QUIT`, `USR1` or `USR2`. Case-insensitive, with an optional `SIG` prefix. |
| `remove` | boolean | No | Remove a finished job's record, output and terminal session. Defaults to false. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns the signal action and observed state. A process can handle a signal and keep running.
If a Unix pipe job dies from a signal, the state names the observed cause,
for example `killed by SIGTERM (exit code 143)`. A tmux wrapper may report
only the numeric status. A handled signal can result in an ordinary exit.
On Windows every supported signal requests forceful termination. For a handed-off shell
command with a recorded Windows job object, gomcp verifies that the shell belongs to
the object and terminates the group, even when another client sends the request.
If an automatically handed-off shell has exited and the job shows
`running (draining output)`, gomcp verifies the remaining group before signalling
it. On Windows it uses the recorded job object. On Unix it checks that a recorded
member still belongs to the group.
For jobs without a recorded object, gomcp tries to stop the process tree. If that
fails, it stops only the parent, so descendants can survive. A finished job can
have its record and output removed without sending a signal.

An invalid signal or unknown ID is an error. gomcp refuses to signal a process whose ownership
it cannot verify. With `remove`, it can discard an unverifiable pipe job's record without touching
its process once publication has finished. A running job's record is retained.

## Example arguments

Use the ID of your own job in place of the sample ID.

```json
{"id":3,"signal":"TERM"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
