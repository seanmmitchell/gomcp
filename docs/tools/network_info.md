# `network_info`

Inspect local interfaces, routes, DNS configuration and sockets. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `sockets` | string | No | `listening` (default), `all` (includes established connections), or `none`. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

When socket helpers are installed but fail, `network_info` includes a diagnostic in the
sockets section. A successful fallback still supplies the listing.

The report starts with the hostname and interface addresses, link state, MTU and MAC address
where available. Route, DNS and socket sections depend on the OS and installed helpers.
When `ss` or a compatible `netstat` is available, listening sockets can include process owners.
The generic `netstat -an` fallback can also include established connections in `listening` mode
and omit owners.

An unknown `sockets` value is an error. A missing helper can leave a section absent or marked
unavailable while the rest of the report succeeds.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"sockets":"listening"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
