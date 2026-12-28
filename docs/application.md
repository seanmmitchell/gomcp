# gomcp application specification

gomcp serves Model Context Protocol (MCP) tools on the machine where its binary runs. Clients can
inspect host state, work with files, run commands, follow jobs and query recorded calls. The OS
account running gomcp determines which files, processes and services its clients can access.

## Process and transport

| Entry point | Observable behavior |
| --- | --- |
| `gomcp` or `gomcp serve` | Serves MCP on stdin and stdout by default. Diagnostics go to stderr. An SSH client can launch one instance per connection. |
| `gomcp serve --http <address>` | Serves stateless streamable HTTP at `/mcp`. Requests need `Authorization: Bearer <token>`. The bearer check returns HTTP 401 for missing or incorrect credentials. On connections to a loopback address, the MCP SDK also requires a loopback Host header and returns HTTP 403 otherwise. The request read timeout defaults to five minutes. The server sets the header timeout to the shorter of 10 seconds and the configured request read timeout. Tool execution has a separate deadline. TLS requires both `--tls-cert` and `--tls-key`. |
| `GET /healthz` | On the HTTP listener, returns `ok` followed by a newline without bearer authentication. The default or configured Host allow-list applies before authentication on both endpoints. It ignores case, ports and one trailing DNS dot. Empty, root-only and disallowed hosts return HTTP 403. |
| `gomcp tools` | Lists tool names and whether the supplied configuration enables them. Unexpected positional arguments return exit status 2. |
| `gomcp audit` and `gomcp audit migrate` | Query recorded calls or create and upgrade the audit schema with the configured database credentials. |
| `gomcp token` and `gomcp version` | Print a random 256-bit bearer token or the build version. |

Stdio skips blank lines. Invalid JSON and nesting beyond 1,000 levels produce a `-32700`
response with a null ID. An undecodable JSON-RPC envelope, an empty batch or duplicate
call IDs within a batch produce a single `-32600` response with a null ID. The server
discards the whole line and continues reading. Oversized frames, protocol violations
such as batching after negotiating a version without batch support, and transport I/O
errors can still terminate the connection.

The HTTP listener accepts up to 400 open TCP connections per process, including connections
in TLS negotiation, uploads and idle keep-alives. At capacity it closes each new socket
before dispatching a request. In stateful mode, up to 40 concurrent HTTP tool calls can
use the same GoMCP session ID. Excess calls for that ID receive HTTP 429 and may be
retried when an active call finishes. MCP transport validation errors retain their original
status and diagnostic even when the session is at capacity. Other sessions have their own allowance.
A supported JSON-RPC batch reserves one slot per session-scoped tool call. If a session
would exceed its limit, the whole HTTP batch receives 429 before any call starts.
Each completed call releases its slot even while another call in the batch is running.
Sessionless requests and stdio calls do not consume this per-session allowance.

| HTTP setting | Environment variable | Default |
| --- | --- | --- |
| `--http-read-timeout` | `GOMCP_HTTP_READ_TIMEOUT` | `5m` |
| `--http-max-connections` | `GOMCP_HTTP_MAX_CONNECTIONS` | `400` |
| `--http-max-connections-per-session` | `GOMCP_HTTP_MAX_CONNECTIONS_PER_SESSION` | `40` |

All three HTTP settings require positive values.

The default HTTP list contains the bind host (local interface addresses for wildcard binds),
machine hostname, `localhost`, `127.0.0.1` and `::1`. Explicit `--allowed-hosts` replaces it.
For a concrete IP bind, both configured and canonical IP forms are allowed.
The logged URL escapes an IPv6 interface zone separator as `%25`. The Host header can
omit the zone used for binding.
On `/mcp`, a present Origin must be one HTTP or HTTPS origin with a listed hostname.
Origin matching ignores one trailing DNS dot. An explicit port must be an integer from 0 to 65535.
A disallowed Origin returns 403 before bearer authentication. Clients may omit Origin.

Malformed nonempty `GOMCP_MAX_OUTPUT` or `GOMCP_AUDIT_OUTPUT` values prevent startup
and `gomcp tools` from running unless overridden by the corresponding command-line flag.

Serve flags override their environment variables, including `JOB_HANDOFF`. `gomcp serve -h` lists the flags,
environment equivalents and defaults. Usage text omits bearer token and audit DSN values.
If `GOMCP_JOB_HANDOFF` is present, `serve`, `call-service` and `tools` ignore it and
warn on stderr even when `JOB_HANDOFF` or `--job-handoff` supplies the actual wait.

When `systemctl status` or `service` reaches its 30-second limit, `service_status` marks
the output as potentially incomplete, even if the helper returned no text.

If `systemctl show` exceeds the output limit, `service_status` returns an error. Narrow
the unit glob or raise `--max-output` to retrieve complete properties.

If Linux omits `MemAvailable`, `guest_health` shows total RAM and marks availability
unknown. Only a measured value can trigger the low-memory warning.

Linux provides the full set of host inspections. Other
platforms advertise the configured tools but may return a partial report, use a fallback helper,
or report an unsupported operation. [Installation and configuration](../README.md#configuration)

`call-service` ignores HTTP bearer credentials. Stdio warns about HTTP-only settings,
including a TLS key supplied on its own.

Use brackets for IPv6 listen addresses, for example `--listen '[::1]:8765'`.
The same rule applies to `GOMCP_HTTP` in a retained environment file.

A non-loopback HTTP listener logs a warning when serving without TLS. The installer accepts
`--tls-cert` and `--tls-key` together and displays an HTTPS endpoint when the effective
environment file specifies TLS. When comparing supplied paths to retained settings,
the installer preserves spaces and quotes inside the paths.

On systemd 247 and later, `deploy/install.sh` enables the `audit-dsn` credential in both the
transport and call-worker units when `/etc/gomcp/audit-dsn` exists. It regenerates these units
from the shipped templates on installation and upgrade. The transport and execution
worker must agree on tool settings. A worker from before `--job-handoff` rejects
forwarded calls from the updated transport even with default settings. Follow the
[systemd upgrade steps](../README.md#systemd-installation-and-upgrades) to let jobs
finish and update both services together.

With the installer firewall enabled, the nftables drop-in reloads the gomcp table as one
transaction and requests a service stop if that fails. This applies to nftables service
starts and reloads. A manual ruleset replacement bypasses the drop-in.

## Discovery and invocation

1. Initialize the MCP connection. The server reports its identity, capabilities and instructions.
   The default instructions describe the host and the available workflow.
2. Send `tools/list` to obtain the tool names, descriptions, input schemas and annotations for
   this instance. The catalog contains up to 20 tools in stateless mode and 23 in stateful mode.
   Shell choice, platform, timeouts, enabled tools and audit settings can affect the descriptions.
   The network policy also affects the advertised reach and `openWorldHint` of `wait_for`.
3. Send `tools/call` with the advertised `name` and an `arguments` object. An ordinary successful
   call returns a text content item. Tool execution errors use the MCP tool-error result.
   The SDK can reject an unknown tool or invalid arguments before dispatch. With auditing
   enabled, gomcp attempts to record the rejection once. [Rejected calls](tools/audit_log.md#result-and-behavior)

For example, after initialization a client can check host health in either mode.

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"guest_health","arguments":{}}}
```

The example in each [tool specification](../README.md#tools) supplies just the `arguments` object.
For tools available in both modes, examples use stateless arguments. Add the open `session` ID
when required by the stateful schema. The default output budget is 100,000 bytes. Clipping can
retain the beginning and end with an omission marker between them, so the returned text can
exceed the budget. Individual tools document their limits and cursors.

For small output budgets, `read_file` reserves at most half for the footer. Large line
limits can extend through the end of the file.

The `find_files`, `search_text` and `list_packages` tools reject malformed globs even
when the syntax error follows a wildcard.

Directory listings, file metadata and search result paths display control characters as escapes
such as `\n` for a newline and `\t` for a tab. The job list uses the same convention for
working directories and commands.

The `journal` syslog fallback rejects unit globs. Supply a literal unit name or use a host with `journalctl`.

With `journal` and `grep`, exit status 1 from `journalctl` succeeds only for empty output
or the standard `-- No entries --` marker. Other diagnostics return a tool error.

## Access and tool availability

The server runs tools with the host account's permissions. The shell can exercise that account's
sudo privileges. Separately, `--sudo` permits specific inspection helpers to use passwordless
sudo. A client that can reach a shell-enabled server can act as that OS user.

| Configuration | Effect on discovery and calls |
| --- | --- |
| `--read-only` | Removes `bash`, `job_*`, `write_file`, `edit_file` and `session_close`. Read-only tools advertise `readOnlyHint`. |
| `--disable <names>` | Omits named tools. Disabling `bash` also removes all four job tools. Stateful mode requires its session-management tools and rejects attempts to disable them individually with this flag. |
| `--audit-db off` | Removes `audit_log` and disables receipts. With Bash enabled, a private worker owns jobs across stdio disconnects. |
| `--wait-mode`, `--wait-targets` | Port and URL waits default to this host (`local`). Use `allow` to add destinations, `block` to exclude addresses or ranges, or `open` to permit any destination. IPv4-mapped IPv6 CIDRs require a prefix of at least `/96`. The policy also applies on redirects. [Network policy](tools/wait_for.md#network-policy) |

When socket helpers are installed but fail, `network_info` includes a diagnostic in the
sockets section. A successful fallback still supplies the listing.

The HTTP token grants access to all tools exposed by that instance. Sessions and job IDs are
shared within a server's state, so clients that need different privileges require separate OS
accounts and private state. Read-only access can still reveal information visible to the service
account through logs, process listings and readable files.

## Sessions and path resolution

On FreeBSD, private-state checks require the kernel to identify the opened path with
`F_KINFO`. An unverifiable starting path fails the call. Recursive searches skip an
unverifiable subdirectory and count it as unreadable.

Stateless calls start independent shells. The file tools expand `~` and resolve relative paths
against the service user's home directory. Windows file tools accept local paths and refuse
network shares, mapped network drives and device paths.

Before appending, `write_file` checks that the opened file still matches the resolved
target. If they differ, it refuses the append.

In `--mode stateful`, [session_start](tools/session_start.md) allocates an ID. It is required
on subsequent calls except for `guest_health`, `session_start` and `session_list`. With shell
access, each session owns a workspace and resolves relative paths against its working directory.
Completed foreground calls can save the working directory and exported scalar variables when
`bash`, `sh`, `dash` or `ash` takes the command through `-c`. Other shells start each call
in the session directory. A one-off `cwd` override leaves the session directory in place.
A background shell job inherits a snapshot of the session's shell state.
A stateful server without shell access uses sessions to group calls. Its relative file
paths resolve from the service user's home directory.

Session records survive transport restarts under `<data-dir>/sessions`. Closing or expiring a
session discards saved environment values. Cleanup removes an empty, owned workspace when it
can establish that it is unused. A nonempty workspace and running jobs survive. The default
idle limit is seven days and is enforced while a stateful server uses that directory.

## Jobs, deadlines and cancellation

| Call type | What the client receives |
| --- | --- |
| Foreground shell | Combined output and exit code, a job ID after a 15-second initial wait, or a timeout notice. The default execution deadline is 15 minutes, capped at 24 hours. |
| Immediate background job | A job ID. Windows runs shell jobs with pipes. Unix can also use tmux. Native background tools publish their result at completion. |
| Foreground call with timeout handoff | A completed inline result if it finishes in time, otherwise a job ID when an extension is allowed. A handed-off shell command keeps its original closed stdin and uses pipes. |
| Condition wait | Elapsed time and the observation that satisfied the condition, or a tool error at timeout. Monitoring a job with `wait_for` leaves that job running if the wait expires. |

For file patterns, `wait_for` skips the rest of a line already in progress when a wait
starts. If it cannot read the initial line boundary, the wait returns an error.
Use `existing: true` to include earlier text.

For [Bash](tools/bash.md), `--job-handoff` (`JOB_HANDOFF`) controls the initial wait.
Positive waits below `5s` fall back to the `15s` default. Values of `5s` or more
apply as configured. Set `0`, `0s` or `none` to disable early handoff.
Early handoff uses the same process
and preserves the execution deadline, including any configured extension. It applies when
`background_on_timeout` is omitted or null, the timeout exceeds the wait and fits the job
maximum, `--max-output` is at least 23 bytes, and `job_list`, `job_output` and
`job_kill` are enabled. During the initial wait, output stays in a bounded memory
buffer. A handoff creates the job, copies the buffered output into its log and
starts retention cleanup. Output beyond the initial budget has its middle elided
before handoff. A short output budget can reduce the reply to the job ID.
An explicit boolean keeps the call in the foreground until completion or its
execution timeout. When an extension is granted without early handoff, gomcp
checks retention and opens a visible job log at launch. An inline result reads
that log at shell exit and removes the record. Native tools keep their own wait
and handoff policies.

Cancelling a foreground Bash call before handoff stops the command. Stop and the
execution deadline still apply while an automatic handoff or hard-stop call collects
the last output from children of an exited shell. After handoff,
cancelling a pending read leaves the job and its read position intact. An expired output
wait reports the job's observed state separately from the wait. Use `job_kill` to stop a job.
An automatic job continues collecting output after the shell exits while children
hold the pipe open. Its execution deadline still applies.

Background logs have no size cap. When space permits, `job_list` and `job_output`
stream reads warn at 1 GiB.
Remove finished jobs with `job_kill` and `remove: true` to reclaim space.

Shell and native tool calls can supply a short `title` when starting a job or handing one
off. Full launch replies, the [job list](tools/job_list.md) and output headers show the saved title.
Compact replies prioritize job IDs, status and read timeouts.
Clients can repeat it alongside the job ID so a pending read identifies the work.

A background pipe job can appear as finishing while its owner records the exit code.
Other processes retain the job during that interval.
On Unix, a directly observed signal death gives a shell-style status of 128 plus
the signal number. Bash and pipe jobs also identify the signal. Pipe jobs keep
the numeric `.exit` file and record the cause separately in `.signal`. With only
a numeric status, including legacy `-1`, readers report just that status.

For tmux jobs, `job_input` sends long text in UTF-8 chunks before Enter and named keys.
If a later chunk fails, earlier text may already have reached the job.

Use [job_output](tools/job_output.md) to collect results, [job_input](tools/job_input.md) for
interactive input and [job_kill](tools/job_kill.md) to signal a job. Immediate background jobs
have a seven-day runtime limit by default. A `wait_for` started this way still times out after one minute
by default if the condition remains unmet. The configured job maximum bounds requests for extra time. [Handoff limits](../README.md#continue-a-foreground-command-at-its-timeout)

For pipe jobs, `job_input` refuses `C-d` while a write is pending. Retry after the job
reads its earlier input. Once stdin closes, later keys in the same call and subsequent
input are rejected. Use `job_kill` to signal a job after closing stdin.

On HTTP, cancel an active call by closing its original request. A cancellation notification on
a separate HTTP request cannot target it. On stdio, an explicit MCP cancellation can stop an
active call. With auditing enabled, a call accepted by the worker can finish after the transport
restarts or the stdio client disconnects. `guest_health`, `audit_log` and `session_list` run in
the transport itself. Reconnect to the same state and audit store to inspect the receipt before
retrying. gomcp never replays an interrupted command.
With auditing off, a stdio disconnect cancels foreground work. Published jobs
remain accessible through `job_list` using the same data directory.

## Storage and audit

| State | Location and lifetime |
| --- | --- |
| Jobs and output | `<data-dir>/jobs`. At job launch, gomcp prunes older records beyond the most recent 50 confirmed finished jobs. Jobs of unknown state are retained. |
| Sessions | `<data-dir>/sessions`. Exported values can include credentials. Shell workspaces default to `~/gomcp-workspaces/<id>`. |
| Audit database | SQLite at `<data-dir>/audit.db` by default. PostgreSQL can collect records from multiple hosts. Use `sslmode=verify-full` with a trusted CA for remote connections. Startup validates `--audit-retention` before opening the store. Empty, `0` and `none` retain completed records indefinitely. |

Opening the store checks up to 256 entries in the private `active-calls` directory.
Cleanup skips recent files, live or uncertain owners and files still locked by a worker.
Both the call start and file modification must be at least a minute old. Workers use
the persistent `.sweep` lock to coordinate file creation with cleanup. A later open can
remove files left behind. Unfinished receipts remain available for result retries.
A worker waits for cleanup only until its audit context ends or five seconds elapse,
whichever comes first. If it cannot publish the activity file, it keeps the saved
receipt and can still record the result.

The `gomcp audit` command validates `--since` before opening the database. With `--id`,
the duration still has to be valid but does not filter the result.

With auditing enabled, gomcp records calls refused during shutdown even when the tool
would normally run in the call worker.

PostgreSQL upgrades from before schema version 4 can block access to `tool_calls` during
an index build. For shared databases, use the [owner migration procedure](../README.md#audit-log)
and configure servers with `--audit-migrate=false` to check the schema at startup.

An audit receipt records a call's start, identity and arguments, then its outcome, duration and
retained output. A record without a result can appear as `RUNNING`, `INTERRUPTED` or `UNFINISHED`.
SQLite requires a plain path. URI query options, `file:` and `:memory:` are unsupported.
Startup requires the configured audit database to open successfully. After startup, call recording
is best effort by default. With `--audit-required`, gomcp refuses a call whose start cannot be
recorded. `audit_log` remains available and is itself recorded at completion. Combining
`--audit-required` with `--audit-db off` is a startup error.

The guard compares the data root, jobs and sessions directories and SQLite files by identity.
It cannot identify every hard link to a file beneath those directories or a separate mount
of a nested directory. Keep private files and subdirectories out of shared paths.

Servers without shell access restrict reads of their own private state, withhold output and
sensitive arguments in audit results and disable audit text searches. `--audit-log-details`
enables full audit queries and lets the file tools access this server's data directory, SQLite
database and its sidecar files with the service account's permissions. On a shared PostgreSQL
store, `audit_log` is restricted to the current host by default. With `--audit-log-all-hosts`,
an unfiltered query can return records from every host visible to the database role.
[Audit queries and deployment options](../README.md#audit-log)
