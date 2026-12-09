# `session_start`

Open a session for a named task and obtain its ID. Available in stateful mode, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `topic` | string | Yes | Short, nonempty description of the task. Whitespace is normalized. Long labels keep a UTF-8 prefix of up to 200 bytes followed by a truncation marker. |
| `session` | string | No | Accepted for clients that pass a session on every call. A new ID is always allocated. |

## Result and behavior

Returns a newly allocated ID such as `s1a2b3c4d5e6f`. With shell access it also returns the
private workspace path. Without shell access the session groups calls for auditing. Each call
to this tool creates a new session. Use [session_list](session_list.md) to recover an existing ID.

A blank topic or inability to create the session state or workspace fails the call. Later calls
that require a session must supply its open ID.

## Example arguments

```json
{"topic":"Review documentation"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
