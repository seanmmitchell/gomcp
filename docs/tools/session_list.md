# `session_list`

List sessions or inspect a single session by ID. Available in stateful mode, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `id` | string | No | Select one session for detail. Takes precedence over `all`. |
| `all` | boolean | No | Include closed and expired sessions still on record and lift the default 20-session listing limit. |
| `session` | string | No | Accepted from the caller. Use `id` to choose the session to inspect. |

## Result and behavior

By default, lists the 20 most recently used open sessions, with ID, state, age, last use,
client and topic. The listing includes the working directory when audit details are
available. Detail lookup shows the workspace and, for open sessions, names of exported
and unset variables. A shell-enabled server also lists the session's recorded jobs with
their IDs and states. Variable values are never displayed.

Without shell access, directory and environment details are withheld unless audit details are
enabled. Once cleanup finishes, a closed record can expire when the session's idle limit has
elapsed since closure. A session created with `--session-idle none` keeps its closed record.
An empty listing succeeds. A malformed or unknown detail ID returns an error.

## Example arguments

```json
{"all":true}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
