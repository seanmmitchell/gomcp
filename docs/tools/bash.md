# `bash`

Execute a command as the service account using the configured shell. Available in both session modes when this tool is enabled and `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `command` | string | Yes | Nonempty command string passed to the configured shell. |
| `cwd` | string | No | Working directory for this call. Defaults to the session directory or service user's home. |
| `timeout` | integer | No | Execution limit in seconds from launch (default 900, cap 86,400). Early handoff preserves this deadline. For an immediate job the default is seven days. Use `-1` to request no job limit, subject to server policy. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start a job immediately. Defaults to false. Use true for interactive input. |
| `background_on_timeout` | boolean or null | No | Omit or pass null for automatic early handoff and the server's extension policy (default off). Either boolean waits for the execution timeout. False stops there, true requests an extension and requires `job_output`. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

An inline result combines stdout and stderr and ends with the numeric exit code or a timeout
notice. A command that exits nonzero still returns a normal shell result. An empty command or
a shell that cannot be started produces a tool error. Foreground stdin is closed.

Job logs have no configured size cap. Monitor disk usage and redirect high-volume output
to storage with a rotation policy. `job_list` and stream reads warn at 1 GiB when space permits.

On Unix, a signal that kills the directly observed process produces a result
such as `[killed by SIGTERM] [exit code 143]`. The code is 128 plus the signal
number. An ordinary `exit 143` produces only `[exit code 143]`. A surviving
shell can report a child's exit status without exposing the signal.

By default a command still running after 15 seconds returns its job ID and expiry.
The same process continues with its existing deadline and closed stdin.
With automatic early handoff or a hard stop, the command stays private during
the initial wait and uses a bounded output buffer.
On handoff, the job log starts with that buffer, including an omission marker if
the output exceeded `--max-output`. Subsequent output goes directly to the log.
Use `background: true` to capture a full log from launch. A command that finishes
inline creates no job and leaves older job records alone. If the shell exits
before handoff, gomcp allows up to three seconds for inherited stdout and stderr
writers to finish.
Stop and the execution deadline still apply to the process group during that wait,
even for commands with a timeout of 15 seconds or less.
After automatic handoff, gomcp continues reading the pipe until EOF or the
execution deadline. Use `job_kill` to stop remaining writers in the group.

Early handoff requires `job_list`, `job_output` and `job_kill`, an execution limit longer than
the initial wait and a job maximum large enough for that limit. The server can adjust
the wait with `JOB_HANDOFF` or `--job-handoff`. The server warns at startup if
it finds the ignored spelling `GOMCP_JOB_HANDOFF`. Positive waits below `5s` use the
`15s` default. Set `0`, `0s` or `none` to disable early handoff and wait for completion
or the execution timeout. If the normal reply would be clipped, early handoff
returns only `job <id>`. Output budgets below 23 bytes
disable early handoff to reserve space for any job ID. A stateful shell that is
still restoring its session must finish that step before handoff.
Closing a session after restoration leaves the active command eligible for handoff.
If the deadline expires during startup on this path, the timeout message includes
any extension the server granted.

An extension that waits for the foreground timeout uses a different path. This
applies to `background_on_timeout: true` or to a server-granted extension when
early handoff is unavailable. It checks retention and creates a job log at launch,
so the command can appear in `job_list` before its call returns. An inline result
removes that record and includes only output written by shell exit. Use `wait`
in the shell for child writers. If session startup exceeds the extended deadline,
the call can return `context deadline exceeded`.

Cancelling the original Bash call before handoff stops the command. Once handed off,
find it with `job_list`, read it with `job_output` and stop it with `job_kill`.
An expired output wait leaves the job running.

Immediate background execution returns a job ID and reads the initial output, advancing the
job's shared cursor. Check this reply for any prompt before waiting for more output. An
eligible timeout handoff returns the ID of the same command. It uses pipes and retains closed
stdin. An immediate shell job can start even when `job_output` is disabled. Reading more
output through MCP requires that tool.

In stateful mode, a completed foreground call can save its directory and exported variables
when `bash`, `sh`, `dash` or `ash` takes the command through `-c` (for example, `bash -lc`).
With other shells, including `ksh`, directory and environment changes last for one call.
For a supported shell, `cwd` overrides the directory for one foreground call while its
exported variable changes can still carry over. Jobs started immediately or handed off
inherit the session's shell state and keep later changes to themselves.
See [background jobs](../../README.md#background-jobs) for handoff tiers, process-group handling
and job limits.

## Example arguments

```json
{"command":"pwd","timeout":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
