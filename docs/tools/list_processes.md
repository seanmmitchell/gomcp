# `list_processes`

Inspect processes visible to the service account. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `filter` | string | No | Case-insensitive substring of the user or command line. |
| `sort` | string | No | `cpu` (default), `mem` (resident size), `pid` (ascending), or `time` (oldest first). |
| `limit` | integer | No | Maximum rows. Defaults to 50. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns a table with PID, parent PID, user, CPU and memory percentages, resident size, elapsed
time and command line, followed by the number shown and matched. Filtering precedes sorting and
limiting. Linux systems with BusyBox `ps` can return fewer metrics.

An unsupported sort key or failed `ps` invocation returns a tool error. Windows reports this tool
as unsupported. Command lines can contain sensitive arguments.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"sort":"mem","limit":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
