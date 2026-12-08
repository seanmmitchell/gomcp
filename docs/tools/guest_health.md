# `guest_health`

Check the host and the amount of work gomcp is handling in one call. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `session` | string | No (stateful only) | Open session ID for attributing this check. Omit for a host-wide check without a session. |

## Result and behavior

The first line is `status: ok` or `status: WARNING` with the reasons. Fields below describe the
host, service account, server, open sessions, running jobs and active MCP calls. Warnings cover
conditions such as less than 10% memory available, a root filesystem at least 90% full, failed
systemd units or an unsynchronized clock.

Fields depend on the host. A failed activity query produces an unknown count. Unverified work
has a separate count, and an unavailable metric need not make the call fail.

## Example arguments

```json
{}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
