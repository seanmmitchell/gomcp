# `write_file`

Create, replace or append to a regular file. Available in both session modes when this tool is enabled and `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | Yes | Destination file. Missing parent directories are created. |
| `content` | string | Yes | Text to write. An empty string is valid. |
| `append` | boolean | No | Append at the end. The default replaces the existing content. |
| `mode` | string | No | Octal permission string, such as `0600`. A new file defaults to `0644` subject to umask. Existing permissions are preserved when omitted. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Returns the action, byte count and path. Parent directories are created as needed. A symlink
writes through to its target. Existing open handles and hard links see the change because
writes are in place.

Invalid octal permissions, a protected path or a nonregular target produce an error. A failed
replacement attempts to restore the old content. A failed append reports how much was added. Check the file before retrying. A crash, concurrent reader or truncating filesystem fallback can
expose partial content. See [file writes and path handling](../../README.md#files-and-directories).

## Example arguments

```json
{"path":"notes/status.txt","content":"ready\n","mode":"0600"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
