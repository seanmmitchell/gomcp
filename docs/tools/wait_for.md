# `wait_for`

Wait until a host condition is true, a matching line appears, or a job finishes. Available in stateless and stateful modes, including read-only servers.

## Arguments

| Name | JSON type | Required | Meaning |
| --- | --- | --- | --- |
| `service` | string | One of six | Systemd unit to watch. |
| `state` | string | No | Desired active state for `service`. Defaults to `active`. |
| `port` | string | One of six | TCP port string from `1` to `65535`, or `host:port`. Both `"8080"` and `":8080"` use `127.0.0.1`. |
| `closed` | boolean | No | With `port`, succeed on a refused connection. A DNS failure, timeout or unreachable host does not establish closure. Defaults to false. |
| `url` | string | One of six | HTTP or HTTPS URL to request with GET. |
| `status` | integer | No | Required HTTP status for `url`. Defaults to any 2xx response. An explicit 3xx status checks the redirect response itself. |
| `contains` | string | No | Literal substring required in the first 1 MiB of the URL response body. |
| `insecure` | boolean | No | Skip TLS certificate verification for this URL wait. Defaults to false. |
| `file` | string | One of six | Path to watch. An existence check can match a directory. A line pattern requires a regular file. |
| `journal` | string | One of six | Systemd unit whose messages must match `pattern`. The initial lookback starts about one second before the wait, rounded down to a whole second. Later queries follow the journal cursor. |
| `pattern` | string | With `journal` | Regular expression matched against a line in `file`, `journal` or job output. Required with `journal`. |
| `match_lead_and_tail_whitespace` | string or boolean | No | With `pattern`, `"auto"` (default) accepts matches with or without the supplied outer whitespace. `true` requires that whitespace and `false` trims it from the query. |
| `existing` | boolean | No | With `file` or `job` and `pattern`, also consider earlier lines. Defaults to false. |
| `job` | integer | One of six | Positive job ID. Wait for completion, or for output when `pattern` is supplied. |
| `timeout` | integer | No | Condition timeout in seconds. Defaults to 60, capped at 7,200 by default. The same foreground deadline controls an eligible handoff. |
| `title` | string | No | Short purpose to save if this call starts a job. Reuse it in `job_output` calls. Omit commands and secrets. |
| `background` | boolean | No | Start the tool as a job and return its ID. Defaults to false. Requires `job_output`. |
| `background_on_timeout` | boolean or null | No | Continue eligible foreground work as a job at the deadline. Omit or pass null for the server default (false unless configured). Requires `job_output`. |
| `session` | string | Stateful only | An open ID from `session_start`. Omit this field in stateless mode. |

## Result and behavior

Supply exactly one of `service`, `port`, `url`, `file`, `journal` or `job`. For example, a URL
and a status code form one condition. A journal wait requires a pattern. File and job patterns
normally watch newly written lines. A job pattern requires `job_output` and leaves its read
cursor alone. A job wait without a pattern also works on a read-only server sharing the
job store. It succeeds on completion even if the job exited nonzero and includes
the terminating signal when a Unix pipe job recorded one. A journal wait
matches message lines from `journalctl` and requires that executable. On a host with
only syslog files, use a file condition.

For file patterns, `wait_for` skips the rest of a line already in progress when a wait
starts. If it cannot read the initial line boundary, the wait returns an error.
Use `existing: true` to include earlier text.

For a file pattern, each poll reads the newest 8 MiB of unread data and skips a line cut by
that boundary. This limit also applies to the first poll with `existing: true`. A missing
file can appear during the wait. If the service account lacks permission to inspect the path
or read a file for a pattern, the wait returns the permission error.

Job patterns scan the selected range, skipping individual lines longer than 8 MiB.
If Bash clipped output before handoff, they also skip the omission marker and
any lines cut by it.
They match terminal-cleaned lines both with and without their LF or CRLF ending, so
`ready$` and `ready\s` can match the same completed line. A growing prompt can match
before a newline arrives. If a line was already in progress when a new-only wait
started, the wait skips the rest of that line. Use `existing: true` to match a prompt
that started earlier or a marker returned at launch. This works even after the job exits.

Success reports the elapsed time, check count and last observation. A timeout is a tool error
and leaves the watched job running. When a new-output wait skipped earlier job output,
a miss reports that and suggests `existing: true`. If the job ends before a match, the
error includes the job state, the pattern and a terminal-cleaned excerpt from the final
512 bytes of the log, when available. A malformed regex or a blocked destination can
also fail before the deadline.

With `background: true`, the returned ID identifies the wait itself. For a new-output
pattern, the worker establishes its starting position before returning a handle to a
running wait. The caller can then trigger the event it wants to observe. The same checks
continue across a foreground handoff. If the job has a deadline, the launch reply gives
its expiry. The condition uses `timeout` or, if omitted, `--wait-timeout`.
With default settings, a condition that remains unmet times out after 60 seconds even though
the job has a seven-day runtime limit. A foreground wait that hands off can continue until
its extended deadline, subject to `--wait-max-timeout` and the job maximum.

## Network policy

`--wait-mode` (`GOMCP_WAIT_MODE`) accepts four case-insensitive values.

- `local` (default) permits loopback, unscoped unspecified addresses (`0.0.0.0` and `::`)
  and addresses on active interfaces, including virtual IPs. With a scoped IPv6 destination
  such as `[fe80::1%eth0]:22`, the named interface must be up and have that address.
  The server validates any configured targets at startup and warns that they are unused.
- `allow` adds the IPs, CIDRs and hostnames in `--wait-targets` (`GOMCP_WAIT_TARGETS`).
  A listed hostname permits every address it resolves to. Matching ignores ASCII letter case
  and preserves a trailing dot. Use the ASCII IDNA form for internationalized URL hostnames.
  A wildcard (`*`) permits any destination. For an unlisted name, the server tries only
  the resolved addresses permitted by the policy.
- `block` permits every address except the listed IPs and CIDRs, including when a listed
  address belongs to this host. If any address in a DNS answer is blocked, the entire name
  is refused before dialing. A hostname or `*` in the block list fails startup.
- `open` permits any destination and skips target validation.

Separate targets with commas. IPv4-mapped IPv6 CIDRs require `/96` or longer. For example,
`::ffff:192.0.2.0/120` is equivalent to `192.0.2.0/24`. Address rules apply across interfaces, so a rule with an IPv6
zone is invalid. A hostname ending in an all-numeric label also fails validation. The deprecated
`--wait-hosts` (`GOMCP_WAIT_HOSTS`) supplies the list when the new setting is absent and
selects `allow` if the mode was omitted. An explicit `--wait-targets=` clears an inherited list.

The policy applies after name resolution, at connection time and on each HTTP redirect.
DNS queries can leave the host even when the connection is refused. URL waits ignore
environment proxy settings. The tool advertises `openWorldHint` when the policy permits
off-host connections.

## Example arguments

```json
{"file":"notes/status.txt","pattern":"^ready$","existing":true,"timeout":15}
```

To find a marker the job may already have printed, use the job ID returned at launch.

```json
{"job":7,"pattern":"^ready$","existing":true,"timeout":15}
```

[Application specification](../application.md) · [Tool index](../../README.md#tools)
