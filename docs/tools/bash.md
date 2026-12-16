# `bash`

Execute a command as the service account using the configured shell. Available in both session modes when this tool is enabled and `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `command` | string | Yes | Nonempty command string passed to the configured shell. |
| `cwd` | string | No | Working directory for this call. Defaults to the session directory or service user's home. |
| `timeout` | integer | No | Seconds before a foreground stop or handoff (default 900, cap 86,400). For an immediate job the default is seven days. Use `-1` to request no job limit, subject to server policy. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start a job immediately. Defaults to false. Use true for interactive input. |
| `background_on_timeout` | boolean or null | No | Let eligible foreground work continue as a job at its deadline. Omit or pass null to use the server setting (default false). Requires `job_output`. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Foreground calls combine stdout and stderr and end with the numeric exit code or a timeout
notice. A command that exits nonzero still returns a normal shell result. An empty command or
a shell that cannot be started produces a tool error. Foreground stdin is closed.

Job logs have no configured size cap. Monitor disk usage and redirect high-volume output
to storage with a rotation policy. `job_list` and stream reads warn at 1 GiB.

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
at a timeout inherit the session's shell state and keep later changes to themselves.
See [background jobs](../../README.md#background-jobs) for handoff tiers, process-group handling
and job limits.

## Example arguments

```json
{"command":"pwd","timeout":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
