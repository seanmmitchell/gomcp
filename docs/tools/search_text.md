# `search_text`

Find matching lines in a file or across a directory tree. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `pattern` | string | Yes | Nonempty RE2 regular expression, or text when `literal` is true. |
| `match_lead_and_tail_whitespace` | string or boolean | No | With `pattern`, `"auto"` (default) accepts matches with or without the supplied outer whitespace. `true` requires that whitespace and `false` trims it from the query. |
| `path` | string | No | File or directory to search. Defaults to the session working directory or service user's home. |
| `glob` | string | No | During a directory search, restrict files by base name, such as `*.go`. An explicitly named regular file is searched regardless of its name. |
| `ignore_case` | boolean | No | Ignore case in `pattern` only. The `glob` filter remains case-sensitive. Defaults to false. |
| `literal` | boolean | No | Treat `pattern` as literal text. Defaults to false. |
| `max_results` | integer | No | Maximum matching lines. Defaults to 200, capped at 100,000. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns `path:line: text` matches with 1-based line numbers and a summary. The path displays control
characters as escapes such as `\n` and `\t`. By default the
search is case-sensitive. Recursive searches skip binary files, files over 32 MiB, special
files and protected paths. An explicitly requested file over 32 MiB produces an error.
If the service account lacks permission to open a named file, the call returns the permission
error. A recursive search counts unreadable entries in its summary and continues.

Matching checks each scanned line both with and without its line ending. For example,
`ready$` and `ready\r\n` can match the same CRLF-terminated line. Interior spaces,
escaped whitespace and whitespace-only queries retain their meaning in every whitespace mode.
The display keeps the first 300 bytes of the line on a UTF-8 boundary
and adds a marker when clipped, so the matching text can fall outside the displayed excerpt.
If a line exceeds the 1 MiB scanner limit, the rest of that file goes unsearched and the file
counts as skipped. An empty pattern, invalid regular expression or malformed glob fails the call. Glob validation covers the entire filter, even after a wildcard.
The summary reports when the output budget or match limit stops the search.

On FreeBSD with private-state checks enabled, an unverifiable search root fails the call.
An unverifiable subdirectory is skipped and counted as unreadable, even if a later
match stops the search at its result or output limit.

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"path":".","glob":"*.go","pattern":"func main","literal":true,"max_results":5}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
