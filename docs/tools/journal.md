# `journal`

Read recent system logs under the service account's access policy. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `unit` | string | No | Restrict to this unit, such as `gomcp.service`. |
| `lines` | integer | No | Most recent entries. Defaults to 100, capped at 10,000. |
| `since` | string | No | Start of the journal time window, such as `1 hour ago`. |
| `until` | string | No | End of the time window in the same format as `since`. |
| `priority` | string | No | Severity threshold from `emerg` (0) through `debug` (7), or a range such as `err..warning`. |
| `grep` | string | No | Regular expression to match against messages. |
| `match_lead_and_tail_whitespace` | string or boolean | No | With `grep`, `"auto"` (default) accepts matches with or without the supplied outer whitespace. `true` requires that whitespace and `false` trims it from the query. |
| `boot` | boolean | No | Limit the query to the current boot. Defaults to false. |
| `kernel` | boolean | No | Return kernel messages. Defaults to false. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

The `journal` syslog fallback rejects unit globs. Supply a literal unit name or use a host with `journalctl`.

With `journal` and `grep`, exit status 1 from `journalctl` succeeds only for empty output
or the standard `-- No entries --` marker. Other diagnostics return a tool error.

The server applies the whitespace setting to `grep` and validates the resulting expression
with Go's regular expression engine. With `journalctl`, it passes that expression to
`--grep` and returns the most recent matching entries in short ISO format.
An empty match is a successful result. An invalid unit, priority or regular expression is an
error. A helper timeout asks the caller to narrow the query.

Without `journalctl`, gomcp searches the last 16 MiB of `/var/log/syslog` or `/var/log/messages`.
It applies `unit` as a substring, `grep` as a regex, and `lines` as a count. The call succeeds
with a note even when it ignores `since`, `until`, `priority`, `boot` or `kernel`. Inaccessible
or missing logs produce an error.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"unit":"gomcp.service","since":"1 hour ago","lines":20}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
