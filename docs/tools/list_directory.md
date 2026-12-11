# `list_directory`

List the direct children of a directory. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | No | Directory to list. Defaults to the session working directory or service user's home. |
| `all` | boolean | No | Include entries whose names begin with a dot. Defaults to false. |
| `limit` | integer | No | Maximum entries to show. Defaults to 1,000. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Entries are sorted by name and show mode, size, modification time and name. Directories have a
trailing slash and symlinks can show their target. The header gives the entry count and notes
hidden or limited results. The header path, entry names and symlink targets display control
characters as escapes such as `\n` and `\t`. The listing skips protected state when file-access policy requires it.

A missing path, an unreadable directory or a path that cannot be listed returns an error.
Use [find_files](find_files.md) for a recursive search.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"path":".","all":true,"limit":30}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
