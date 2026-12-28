# `service_status`

Inspect a service or list services matching a state. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `name` | string | No | Unit name or supported unit glob. Omit to list services. |
| `state` | string | No | Comma-separated unit states for listing. Defaults to `running,failed`. Use `all` for all loaded services. |
| `lines` | integer | No | Journal lines alongside one unit. Defaults to 20, capped at 1,000. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

When `systemctl status` or `service` reaches its 30-second limit, `service_status` marks
the output as potentially incomplete, even if the helper returned no text.

If `systemctl show` exceeds the output limit, `service_status` returns an error. Narrow
the unit glob or raise `--max-output` to retrieve complete properties.

With systemd and a unit name, the report includes available unit properties and recent status
output. An inactive unit is a valid result. A missing unit is an error. Without a name,
systemd returns a table of matching loaded services and a count. Invalid unit names fail
validation before either backend runs.

On hosts without systemd, gomcp tries `service --status-all` or `service <name> status`.
When the helper completes, the report includes its output and exit code, even for a
nonzero exit. On timeout, the warning replaces the exit code. The state and journal-line
options apply to the systemd path.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"name":"gomcp.service","lines":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
