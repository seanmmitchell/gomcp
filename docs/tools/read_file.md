# `read_file`

Read a range of lines from a regular text file. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | Yes | Path to a readable regular text file. |
| `offset` | integer | No | First line to return, starting at 1 (default). |
| `limit` | integer | No | Maximum lines in the result. Defaults to 2,000. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `timeout` | integer | No | Execution limit in seconds. An inline call without an explicit deadline uses the tool's normal behavior. Handoff uses the server foreground limits. An immediate job uses the job timeout policy. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

For small output budgets, `read_file` reserves at most half for the footer. Large line
limits can extend through the end of the file.

On FreeBSD with private-state checks enabled, an unverifiable open file returns an error.

Returns the lines as text. A partial result identifies the range and gives the next offset
when more lines remain. A very long line may be truncated to fit the output budget. The tool
emits LF after each returned line, including a final unterminated line, and replaces invalid
UTF-8. An empty file returns `(empty file)`.

Keep job logs and session files private. Hard links to individual files outside the protected
directory can still expose their contents. See [audit privacy](../../README.md#audit-log).

A missing or unreadable path, a directory, a special file, a binary-looking file, or an offset
past the end of a nonempty file produces an error. Offsets count lines, unlike the byte offsets
used by [job_output](job_output.md).

With `background: true`, the initial result is a job ID. Read the completed report or diagnostic
with [job_output](job_output.md).

## Example arguments

```json
{"path":"README.md","offset":1,"limit":20}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
