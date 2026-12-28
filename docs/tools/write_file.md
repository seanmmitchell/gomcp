# `write_file`

Create, replace or append to a regular file. Available in both session modes when this tool is enabled and `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `path` | string | Yes | Destination file. Missing parent directories are created. |
| `content` | string | Yes | Text to write. An empty string is valid. |
| `append` | boolean | No | Append at the end. The default replaces the existing content. |
| `mode` | string | No | Unix permission bits in octal, such as `0600`. New files default to `0644` subject to umask. On Windows only the owner-write bit controls the read-only attribute. Access control uses the file's Windows ACL. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Before appending, `write_file` checks that the opened file still matches the resolved
target. If they differ, it refuses the append.

Returns the action, byte count and path. Parent directories are created as needed. A symlink
writes through to its target. Existing open handles and hard links see the change because
writes are in place.

Invalid modes, protected paths and nonregular targets produce errors. An in-place replacement
that fails while writing attempts to restore the old contents. A failed append reports any bytes
already added. A permission or close error can arrive after all bytes were written. Read the
file and check its mode before retrying, especially before appending again. On Unix a write
can clear set-user-ID or set-group-ID bits. Concurrent readers can see a partial write, and a
crash or a filesystem that requires truncation can leave partial content.
On macOS and FreeBSD, retrying a FUSE write with truncation requires either `bash` or
`--audit-log-details` to be enabled.
See [file writes and path handling](../../README.md#files-and-directories).

## Example arguments

```json
{"path":"notes/status.txt","content":"ready\n","mode":"0600"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
