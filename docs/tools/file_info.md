# `file_info`

Inspect metadata for a single filesystem path. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | Yes | File, directory or link to inspect. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Reports type, size, mode, modification time and owner when available. For a link it reports the
target and resolution status. Metadata fields display control characters as escapes such as `\n` and `\t`. For a readable regular file it classifies empty, binary or text
content and counts lines for text files up to 256 MiB. For a directory, `entries` gives
the count. If the service account can inspect the directory's metadata but cannot list
its contents, `entries` reports `unreadable` and the underlying error.

A broken symlink can still return link metadata. A file whose metadata is visible but whose
contents cannot be opened may report `unreadable`. Missing or protected paths produce errors.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"path":"README.md"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
