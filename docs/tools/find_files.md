# `find_files`

Find entries below a directory by name, type or depth. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | No | Directory to search. Defaults to the session working directory or service user's home. |
| `name` | string | No | Glob matched against the base name of each entry, such as `*.conf`. |
| `type` | string | No | Restrict matches to `file`, `dir` or `symlink` (aliases `f`, `d`, `l`). Omit for all types. |
| `max_depth` | integer | No | Maximum levels below the starting directory. Omission or zero permits unlimited depth. |
| `ignore_case` | boolean | No | Compare base names case-insensitively. Defaults to false. |
| `limit` | integer | No | Maximum results. Defaults to 500, capped at 100,000. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

The `find_files`, `search_text` and `list_packages` tools reject malformed globs even
when the syntax error follows a wildcard.

Returns one path per line in traversal order, followed by a summary. Paths display control
characters as escapes such as `\n` and `\t`. The starting directory itself is
excluded. A symlink supplied as the starting directory is followed. Below it, symlinks can
match as entries and the walk skips their targets. The walk also skips
pseudo-filesystems such as `/proc`, `/sys` and `/dev` when encountered below the start.

The summary identifies skipped unreadable entries and whether the result count or output budget
stopped the walk. An invalid glob, unknown type or inaccessible starting path can fail the call.

On FreeBSD with private-state checks enabled, an unverifiable search root fails the call.
An unverifiable subdirectory is skipped and counted as unreadable.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"path":".","name":"*.go","type":"file","max_depth":2}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
