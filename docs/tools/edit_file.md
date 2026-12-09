# `edit_file`

Replace exact text and return a diff of the proposed or completed edit. Available in both session modes when this tool is enabled and `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | Yes | Path to an existing regular file. |
| `old_text` | string | Yes | Nonempty exact text to find, including whitespace. |
| `new_text` | string | Yes | Replacement text. An empty string deletes the match. |
| `replace_all` | boolean | No | Replace every occurrence. The default requires exactly one. |
| `dry_run` | boolean | No | Return the proposed diff without writing. Defaults to false. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns a replacement count, the line of the first match and a unified diff. Both the input
file and the result must fit within 64 MiB. LF search text can match a CRLF file. Replacements
in a uniformly CRLF file preserve those line endings.

The tool rejects empty search text, identical old and new text, a missing match, or multiple
matches unless `replace_all` is set. A conflicting change detected between reading and writing
fails the edit. A real edit uses the same in-place write behavior as [write_file](write_file.md).

## Example arguments

```json
{"path":"notes/status.txt","old_text":"ready","new_text":"complete","dry_run":true}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
