# `list_packages`

Look up installed package names and versions. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `filter` | string | No | Case-insensitive substring of the package name. A pattern containing `*`, `?` or `[` is a glob matched against the whole name. |
| `limit` | integer | No | Maximum packages to return after filtering. Defaults to 200. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns package names and versions sorted by name, with a summary of matches. gomcp prefers
the native package manager and can try dpkg-query, rpm, pacman, apk or Homebrew.
The report uses one manager's inventory. An empty filter selects all packages in that inventory.
Packages installed through a different manager may be absent. An empty match still returns a summary.

A malformed glob, even after a wildcard, or the absence of a working supported package manager is an error.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"filter":"git","limit":10}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
