# `session_close`

Close an open session and release the state associated with it. Available in stateful mode when `--read-only` is off.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `session` | string | Yes | Open session ID returned by `session_start`. This selects the session to close. |

## Result and behavior

Marks the session closed so later calls using the ID fail. Its saved environment is deleted.
The response reports whether the workspace was removed or retained. An empty owned workspace
can be removed once active calls and jobs release it. Files and running jobs survive closure.

An invalid or already closed session is an error. A server without shell access cannot close a
session created by a shell-enabled server. If cleanup fails after the close was recorded, the
error says the session is closed and cleanup will be retried.

## Example arguments

Use the ID returned by `session_start` in place of the sample ID.

```json
{"session":"s1a2b3c4d5e6f"}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
