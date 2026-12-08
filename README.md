# gomcp

gomcp gives a [Model Context Protocol](https://modelcontextprotocol.io) client a shell, file access
and a view of the host's health, processes, services and logs. It runs on the host as a single
Go binary. Connect over SSH from Claude Code or over streamable HTTP from Open WebUI and other clients.

> **Shell access.** A client can run commands with the service account's permissions, including
> any passwordless sudo access. Use a host and network you control. Restrict HTTP access with a
> firewall and protect the bearer token like an SSH key. Use `--read-only` for inspection.

[Install](#install) · [Connect a client](#connect-a-client) · [Tools](#tools) ·
[Sessions](#stateful-mode-sessions) · [Background jobs](#background-jobs) ·
[Audit log](#audit-log) · [Configuration](#configuration)

## Install

Download and extract the [release archive](https://github.com/seanmmitchell/gomcp/releases)
for the **host running gomcp**. Releases cover Linux (amd64, arm64, armv7, 386), macOS and
Windows (amd64, arm64), and FreeBSD (amd64). Linux supports the full tool set. On other systems
the shell and file tools work, while host inspection depends on the utilities available.

To install with Go, run `go install github.com/seanmmitchell/gomcp/cmd/gomcp@latest`.
To build this checkout, use Go 1.26 or later and run `make build`. The binary is `bin/gomcp`.

## Connect a client

### Claude Code over SSH

Copy the extracted binary to the remote user's home directory and register the SSH command on
your client machine. SSH authenticates the client and carries MCP over standard input and output.

```sh
scp ./gomcp my-vm:gomcp
claude mcp add my-vm -- ssh -T -o BatchMode=yes my-vm ./gomcp
```

### Open WebUI or another HTTP client

On a Linux host with systemd, run the installer from the extracted release directory. Replace
`localadmin` with the service account, `192.0.2.10` with the server's address and `192.0.2.20`
with the client's address. The installer generates a token and `--allow` restricts the port to that client.

```sh
sudo ./deploy/install.sh --user localadmin --listen 192.0.2.10:8765 --allow 192.0.2.20
sudo cat /etc/gomcp/token
```

In Open WebUI, add an MCP server using **streamable HTTP**, enter `http://192.0.2.10:8765/mcp`,
and select **bearer** authentication with the generated token. Other clients send
`Authorization: Bearer <token>` with every request to `/mcp`. Use HTTPS when the token would
cross an untrusted network. The `/healthz` endpoint returns `ok` without authentication.

<details>
<summary>Run HTTP locally without systemd</summary>

From a shell on the host, create a private token file and start the server on loopback.

```sh
(umask 077 && gomcp token > ~/.gomcp-token)
gomcp serve --http 127.0.0.1:8765 --token-file ~/.gomcp-token --allowed-hosts 127.0.0.1
```

Connect the client to `http://127.0.0.1:8765/mcp`. To serve HTTPS directly, set both
`--tls-cert` and `--tls-key`.

</details>

## Tools

When a client connects, gomcp reports the host OS, CPU count, RAM, disk space, user and sudo access.
Each tool returns plain text. Results default to 100,000 bytes, with the middle omitted when
necessary. Run `gomcp tools` to see which tools your configuration enables.

In **stateful mode**, every tool also accepts `session`, the ID returned by `session_start`.
It is required except on `guest_health`, `session_start` and `session_list`, where it is optional.
Stateless mode has no `session` parameter.

### Host inspection

| Tool | Description | Optional parameters |
| --- | --- | --- |
| `guest_health` | Check OS, CPU load, memory, disk, clock sync, sudo access and failed units. Includes warnings and counts of sessions, jobs and active calls. | None |
| `list_processes` | List processes. Filter by user or command line and sort by CPU, memory, PID or age. | `filter`, `sort`, `limit`, `background`, `background_on_timeout`, `timeout` |
| `service_status` | Show one systemd unit and recent logs, or list units by state (running and failed by default). | `name`, `state`, `lines`, `background`, `background_on_timeout`, `timeout` |
| `journal` | Read system logs by unit, time range, priority or message pattern. Can restrict results to the current boot or kernel. | `unit`, `lines`, `since`, `until`, `priority`, `grep`, `boot`, `kernel`, `background`, `background_on_timeout`, `timeout` |
| `network_info` | Show interfaces, routes, DNS and sockets. Choose listening sockets (default), all sockets or none. | `sockets`, `background`, `background_on_timeout`, `timeout` |
| `list_packages` | List installed packages. Filter names by substring or glob. | `filter`, `limit`, `background`, `background_on_timeout`, `timeout` |

### Files and directories

Paths accept `~`. Relative paths start in the service user's home directory, or the working
directory of a shell-enabled session. On Windows the file tools accept local paths only.

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| `read_file` | Read text starting at a 1-based line number. Returns up to 2,000 lines by default. | `path` | `offset`, `limit`, `background`, `background_on_timeout`, `timeout` |
| `write_file` | Write or append text in place, creating missing parents. Set octal permissions with `mode`. | `path`, `content` | `append`, `mode` |
| `edit_file` | Replace one exact match and return a unified diff. Replace every match with `replace_all` or preview with `dry_run`. | `path`, `old_text`, `new_text` | `replace_all`, `dry_run` |
| `list_directory` | List entries with permissions, size, modification time and link targets. Set `all` to include hidden entries. | None | `path`, `all`, `limit`, `background`, `background_on_timeout`, `timeout` |
| `file_info` | Show a path's type, size, owner, permissions and link target. Includes a line count for text files. | `path` | `background`, `background_on_timeout`, `timeout` |
| `find_files` | Find entries by name glob and type. Limit directory depth or result count. | None | `path`, `name`, `type`, `max_depth`, `ignore_case`, `limit`, `background`, `background_on_timeout`, `timeout` |
| `search_text` | Search file contents by regular expression or literal text. Skips binary and large files. | `pattern` | `path`, `glob`, `ignore_case`, `literal`, `max_results`, `background`, `background_on_timeout`, `timeout` |

<details>
<summary>File writes and path handling</summary>

In-place writes preserve the file's identity, ownership and links. Existing readers may see
partial updates, and a crash can leave mixed content. After a failed replacement, gomcp tries to
restore the old content and reports if restoration failed. A failed append reports how much it
added. `edit_file` checks for concurrent changes before writing.

Kernel files and FUSE mounts that refuse in-place writes can require truncation, so a failed
write can leave a short file. On macOS and FreeBSD the FUSE fallback requires `bash` to be enabled.
On Linux a write may wait for an NFS or SMB lease holder to release the file.

Windows file tools reject UNC shares, mapped network drives, device paths and links or junctions
to nonlocal volumes. A target can change between a path check and the open. The shell uses the
service account's normal filesystem access.

</details>

### Shell and background jobs

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| `bash` | Run a command in the configured shell. A foreground call returns combined output and the exit code. A background call returns a job ID. | `command` | `cwd`, `timeout`, `background`, `background_on_timeout` |
| `job_list` | List jobs across connections with their IDs, commands, state, time limits, exit codes and session IDs when available. | None | None |
| `job_output` | Read output since the last read or from a byte offset. Wait for new output or a regex, or view a tmux job's screen. | `id` | `offset`, `wait`, `wait_for`, `screen`, `max_bytes` |
| `job_input` | Send text or a list of keys to a running job and read its reply. Set `no_enter` to omit the newline after text. | `id` | `input`, `keys`, `no_enter`, `wait`, `wait_for` |
| `job_kill` | Signal a job's process group (TERM by default). Set `remove` to delete the finished job and its output. | `id` | `signal`, `remove` |

Where listed, `background: true` returns a job ID immediately. `background_on_timeout: true`
lets eligible work continue as a job when its foreground `timeout` (in seconds) expires.
Use `job_output` to collect the result. [Background jobs](#background-jobs) explains limits,
interactive input and what happens at a deadline.

### wait_for

`wait_for` waits for **exactly one** of the six conditions below. It returns when the condition
holds, or reports the last observation on timeout. All six accept the optional parameters
`timeout` (seconds), `background` and `background_on_timeout`. The default wait is one minute
and the default cap is two hours.

| Choose one parameter | Condition | Additional parameters |
| --- | --- | --- |
| `service` | A systemd unit reaches the requested state. | `state` defaults to `active`. |
| `port` | A TCP port accepts connections. A bare port uses loopback. | `closed` waits for the port to stop accepting connections. |
| `url` | An HTTP GET returns a matching response (any 2xx by default). | `status` selects a status code, `contains` matches body text, and `insecure` accepts an unverified TLS certificate. |
| `file` | A file exists, or a line in the file matches a regular expression. | `pattern` watches new lines. `existing` includes earlier lines. |
| `journal` | A new journal entry for a systemd unit matches a regular expression. | `pattern` is required. |
| `job` | A job ends, or its output matches a regular expression. | `pattern` watches new output and requires `job_output`. `existing` includes earlier output. |

For example, `{"job":3,"pattern":"ready","existing":true,"timeout":30}` checks the job's
existing output and waits up to 30 seconds for a match. It leaves the `job_output` read
position alone. Timing out leaves the job running.

Port and URL waits can connect to loopback and this host's active interface addresses by default.
`--wait-hosts` allows additional IPs, CIDRs or hostnames. Hostnames permit the addresses they
resolve to, and `*` permits any destination. DNS lookups can leave the host even when a connection
is refused. The destination check applies on connection and on each redirect.

### Sessions and audit history

The three `session_*` tools are available in stateful mode. `audit_log` is available when
auditing is enabled. For these tools, the table includes the stateful `session` parameter explicitly.

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| `session_start` | Open a session for a task. Returns its ID and, when the shell is enabled, its workspace. | `topic` | `session` |
| `session_list` | List the 20 most recently used open sessions. Use `id` for details or `all` to include closed sessions. | None | `id`, `all`, `session` |
| `session_close` | Close the session, discard its saved environment and remove its workspace if empty and no job still uses it. | `session` | None |
| `audit_log` | Search past calls, page through matches with `before_id`, or look up one call by `id`. Filter history by session with `in_session`. | `session` in stateful mode | `id`, `tool`, `since`, `failed`, `contains`, `host`, `in_session`, `limit`, `before_id` |

`--read-only` disables `bash`, all four `job_*` tools, `write_file`, `edit_file` and `session_close`.
Disabling `bash` individually also disables the job tools. Read-only tools advertise the MCP
`readOnlyHint` to clients.

## Stateful mode: sessions

By default each shell call starts fresh. Start gomcp with `--mode stateful` to keep a working
directory and exported environment variables across calls.

1. Call `session_start` with a topic, such as `{"topic":"build the API"}`. With `bash` enabled,
   the session starts in a private workspace under `~/gomcp-workspaces/<id>`.
2. Pass the returned ID as `session` on subsequent calls. A completed foreground POSIX shell can
   carry `cd`, `export` and `unset` into the next call. Use `cwd` for a one-off working directory.
   A background job inherits a snapshot and keeps its later changes to itself.
3. Call `session_close` when finished. It deletes saved variables, including their values.
   Files you created and running jobs survive. Idle sessions expire after seven days by default.

Sessions organize work across connections. Clients sharing the same user and data directory can
see each other's jobs and audit history and can stop each other's jobs. Use separate OS accounts
and private data directories when clients need separate permissions.

<details>
<summary>Shell state, restart and idle expiry</summary>

Each call still starts a new shell. Only the working directory and exported scalar variables with
values persist. Functions, aliases, shell options, traps and umask last for one call. An `exec`,
a killed shell or a command's own `EXIT` trap followed by `exit` can prevent state from being
saved. With a non-POSIX shell, calls start in the session directory each time. On Windows,
persistent shell state requires an MSYS2 or Cygwin shell such as Git Bash.

Sessions live under `<data-dir>/sessions` and survive restarts. Exported values, which may include
tokens, are stored in private files (0600 on Unix). Concurrent updates from separate server
processes can overwrite one another. The idle timer starts after the last active call finishes
and uses the limit of the server that created the session. Expiry requires a stateful server
running against that data directory.

On a server without `bash`, sessions group calls in the audit log. Relative paths resolve against
the service user's home. A server with `--read-only` closes sessions by idle expiry.

</details>

## Background jobs

For a long or interactive command, call `bash` with `{"command":"make build","background":true}`.
Read the returned ID with `job_output`. To wait for a prompt, pass a regular expression as
`wait_for` to `job_output`. Use `job_input` to answer and `job_kill` to stop the process group.

Shell jobs use tmux when available. Run the attach command shown by `job_list` as the service
user. For example, `tmux -L gomcp attach -t '=gomcp-3'` attaches to job 3 on the default socket.
Detach with `Ctrl-b d`. The pipe backend captures output and accepts lines of input without a terminal.
Job records and logs live under `<data-dir>/jobs`. gomcp retains the 50 most recent finished jobs.

Commands started with `background: true` default to seven days. Set `timeout` in seconds or use
`-1` to request no limit. `--job-max-timeout` caps the total runtime. A running `gomcp serve`
checks for overdue jobs every minute and sends TERM, then KILL after ten seconds.

### Continue a foreground command at its timeout

Pass `{"command":"make build","timeout":60,"background_on_timeout":true}` to `bash`. If the build
finishes within a minute, you get its output and exit code. Otherwise you get a job ID for the
same build and its expiry. A job handed off this way keeps its original closed stdin. Start an
interactive job with `background: true` so it can receive input.

| Effective foreground timeout | Extra time after handoff |
| --- | --- |
| Under 8 hours | 1 day |
| 8 to under 24 hours | 3 days |
| 24 to under 72 hours | 7 days |
| 72 hours or more | None |

`--max-timeout` limits the foreground deadline. `--job-max-timeout` caps the total from launch.
If no extension fits, the foreground timeout stops the command. On Unix, a hard foreground
timeout sends TERM, then KILL two seconds later. A non-root server cannot signal root-owned
descendants directly. To bound a privileged command, run it under `sudo timeout -k 5 <seconds> <command>`.

File reads, searches, waits and host queries with the background parameters in the tool tables
also support handoff. For example, send `{"path":".","pattern":"build failed","background":true}`
to `search_text`, then use `job_output` for the results. These tools make their results available
on completion. Background execution needs the job tools. A `wait_for` handoff also respects
`--wait-max-timeout`, and external helpers retain their own time limits.

### Recovering after an MCP server restart

With auditing enabled, an accepted call can finish in its execution process after the transport
restarts. Closing a stdio connection also leaves accepted work running. Explicit MCP cancellation
or closing an HTTP request on a live transport cancels its call.

1. Reconnect to the same host, data directory and audit database. Call `guest_health` to see
   active calls and jobs. Use `session_list` to recover a stateful session's ID.
2. Find the call with `audit_log` using `tool` or `in_session`. Read its result by numeric `id`.
   For a background job, use `job_list` and `job_output`.
3. Check the receipt before retrying. gomcp never replays a command. If the execution process
   died, the unfinished receipt remains. `--audit-db off` disables receipt-based recovery.

The stock systemd units keep the worker in `gomcp-calls.service`. Restarting `gomcp.service`
preserves accepted work and pipe-job input. Standalone and stdio servers use a private child
process. A replacement can read its results, but only the original execution process owns pipe
input. See [systemd installation and upgrades](#systemd-installation-and-upgrades) for custom units.

## Audit log

gomcp records each tool call's host, client, arguments and start time, then adds the outcome,
duration and up to 65,536 bytes of output. SQLite is the default at `<data-dir>/audit.db`.
Use `audit_log` from MCP or run the CLI as the service user with the server's audit settings.

```sh
gomcp audit                              # last 24 hours, newest first
gomcp audit --tool bash --since 7d
gomcp audit --failed                     # includes unfinished calls
gomcp audit --session s1a2b3c4d5e6f
gomcp audit --id 42                      # one call and its retained output
```

The MCP tool searches the last seven days by default. It returns 50 matches per page (maximum
1,000). If the footer gives a `before_id`, repeat the same filters with that cursor. A record
without a result shows `RUNNING` while its execution process is alive, `INTERRUPTED` when it
has exited, or `UNFINISHED` when gomcp cannot determine its state.

Auditing is best effort by default. Set `--audit-required` to refuse calls whose start cannot be
recorded. The `audit_log` tool remains available to inspect the database. `--audit-retention 90d`
prunes completed calls 90 days after completion and keeps unfinished receipts.

<details>
<summary>Audit privacy and storage failures</summary>

The audit database can contain commands, file contents, tokens and output from every client.
A server without `bash` withholds all output and errors, hides sensitive tool arguments,
disables `contains` searches and restricts file-tool access to its own state and audit files.
`--audit-log-details` grants access to those details and files. Other servers' data directories,
system logs and process listings can still expose data the service account is allowed to read.
For a separate trust boundary, use a dedicated OS account with a private state directory. Check
its journal access and consider `--disable list_processes,service_status` where process command
lines are sensitive.

Unknown tools and invalid arguments rejected before dispatch produce a failed record with the
tool name and reason. gomcp omits those arguments and the validation message. For accepted
calls, stored arguments over 256 kB retain the first and last 128 kB. Audit displays escape
control characters.

If optional auditing cannot record a start, the worker tries again with the completed call.
If writing a result fails after recording the start, the execution process retries from memory
(up to 1,000 pending results). A shutdown or sustained outage can leave the receipt unfinished.

</details>

<details>
<summary>Share a PostgreSQL audit database across hosts</summary>

Configure each host with its own database role. A shared credential lets any host use the
permissions of every other host. The owner handles schema migrations. As a PostgreSQL superuser,
create the owner and database.

```sql
CREATE ROLE gomcp_owner LOGIN PASSWORD '...';
CREATE DATABASE gomcp OWNER gomcp_owner;
REVOKE CONNECT ON DATABASE gomcp FROM PUBLIC;
-- Before PostgreSQL 15, connect to gomcp and run:
-- REVOKE CREATE ON SCHEMA public FROM PUBLIC; ALTER SCHEMA public OWNER TO gomcp_owner;
```

Run the migration using the owner's DSN initially and after each upgrade.

```sh
gomcp audit migrate --audit-db postgres --audit-dsn-file owner-dsn
```

In the `gomcp` database, create a role for each host. These grants let it insert and read calls
and update result columns. When upgrading an existing role to schema version 4, grant
`UPDATE (finished_at)` on `tool_calls` as well. Leave deletion and pruning to the owner unless
the host needs `--audit-retention`.

```sql
CREATE ROLE gomcp_web01 LOGIN PASSWORD '...';
GRANT CONNECT ON DATABASE gomcp TO gomcp_web01;
GRANT SELECT ON goose_db_version TO gomcp_web01;
GRANT INSERT, SELECT ON tool_calls TO gomcp_web01;
GRANT UPDATE (duration_ms, ok, error, output, output_bytes, finished, finished_at) ON tool_calls TO gomcp_web01;
GRANT USAGE ON SEQUENCE tool_calls_id_seq TO gomcp_web01;
```

By default these grants apply across hosts. To restrict each role to its own records, map it to
the hostname gomcp records and enable row-level security.

```sql
CREATE TABLE gomcp_hosts (db_role name PRIMARY KEY, host text NOT NULL);
INSERT INTO gomcp_hosts VALUES ('gomcp_web01', 'web01');
GRANT SELECT ON gomcp_hosts TO gomcp_web01;
ALTER TABLE tool_calls ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_host ON tool_calls
    USING (host = (SELECT host FROM gomcp_hosts WHERE db_role = current_user))
    WITH CHECK (host = (SELECT host FROM gomcp_hosts WHERE db_role = current_user));
```

The owner can prune completed results across hosts, including records from versions that stored
only a start time and duration.

```sql
DELETE FROM tool_calls
WHERE finished
  AND COALESCE(finished_at, started_at + duration_ms * interval '1 millisecond')
        < now() - interval '90 days';
```

Start each host with its own DSN file. With automatic migration disabled, gomcp checks that
the schema is current. The MCP tool defaults to the local host in a shared database.
`gomcp audit --host web01` selects one host at the CLI.

```sh
gomcp serve --audit-db postgres --audit-dsn-file /etc/gomcp/audit-dsn --audit-migrate=false
```

</details>

## Configuration

Run `gomcp serve -h` for every flag, its environment variable and its default. Command-line flags
override the environment. To get the variable name, capitalize the flag, replace hyphens with
underscores and add `GOMCP_`. For example, `--wait-timeout 30s` is `GOMCP_WAIT_TIMEOUT=30s`.

| To configure | Flags | Default behavior |
| --- | --- | --- |
| Transport and authentication | `--http`, `--token-file`, `--token`, `--allowed-hosts`, `--tls-cert`, `--tls-key` | Stdio. HTTP requires a token and accepts any Host header unless restricted. |
| Available tools | `--read-only`, `--disable`, `--sudo`, `--wait-hosts` | Shell enabled. Inspection helpers run as the service user. Network waits target this host. |
| Foreground commands | `--shell`, `--timeout`, `--max-timeout`, `--background-on-timeout` | Uses `bash -lc` when available. Foreground timeout is 15 minutes, capped at 24 hours. Handoff is opt-in. |
| Waits | `--wait-timeout`, `--wait-max-timeout` | Wait up to 1 minute, capped at 2 hours. |
| Jobs | `--job-backend`, `--tmux-socket`, `--job-timeout`, `--job-max-timeout` | Prefer tmux on socket `gomcp`. Jobs default to 7 days and can request an unlimited runtime. |
| Sessions | `--mode`, `--workspace-dir`, `--session-idle` | Stateless. Stateful sessions use `~/gomcp-workspaces` and expire after 7 idle days. |
| State and audit storage | `--data-dir`, `--audit-db`, `--audit-dsn-file`, `--audit-dsn`, `--audit-migrate` | Local SQLite with automatic migrations. Also supports PostgreSQL or `off`. |
| Audit policy | `--audit-required`, `--audit-retention`, `--audit-output`, `--audit-log-all-hosts`, `--audit-log-details` | Best-effort recording, unlimited retention, up to 65,536 output bytes per call. |
| Client instructions | `--name`, `--instructions`, `--instructions-file`, `--instructions-extra` | Report the name `gomcp` and describe the host, resources and service account on connection. |
| Results and logs | `--max-output`, `--log-level` | Return up to 100,000 bytes per tool result and log at `info` on stderr. |

An absolute `XDG_STATE_HOME` puts state in `$XDG_STATE_HOME/gomcp`. Otherwise gomcp uses
`~/.local/state/gomcp` on Unix or `%LocalAppData%/gomcp` on Windows. Give the
service user a private directory. On Unix, gomcp checks ownership, permissions and links before
using its state, audit database and session workspaces. A service account without a home or
state directory needs an explicit `--data-dir`.

`--sudo` runs `journalctl`, `systemctl` and `ss` through passwordless `sudo -n`. If the sudoers
rule permits only these helpers, also allow `/usr/bin/timeout` to bound their runtime.

Prefer credential files for the bearer token and PostgreSQL DSN. For values from the environment,
a direct value takes precedence over a file. With neither set, gomcp reads the corresponding
`token` or `audit-dsn` credential from systemd.

### Systemd installation and upgrades

Edit `/etc/gomcp/gomcp.env` to configure an installed service. See the
[example environment file](deploy/systemd/gomcp.env.example) and [systemd units](deploy/systemd).
Let active calls and jobs finish before restarting the worker to apply changes.

<details>
<summary>Shared hosts, upgrades and custom units</summary>

- **Shared host.** Set `GOMCP_MODE=stateful` for per-task workspaces. If the account has no
  writable home, set `GOMCP_WORKSPACE_DIR=/var/lib/gomcp/workspaces`. On a fresh install with
  no configured data directory, set `GOMCP_DATA_DIR=/var/lib/gomcp` as well. The stock units
  create `/var/lib/gomcp`. On an existing install, keep the data directory that contains the
  jobs and audit history.
- **Upgrade.** Rerun `deploy/install.sh` from the new release. It retains the token, environment
  file and firewall. `--force` replaces the environment file, `--allow` replaces the allow-list
  and `--no-firewall` removes the firewall. An installer-managed firewall follows the configured
  port. If the installer warns that an older token may have been readable by others, remove
  `/etc/gomcp/token`, rerun the installer and update clients with the replacement token.
- **Configuration changes.** Use `true` or `false` for boolean environment values, with comments
  on separate lines. Invalid `GOMCP_READ_ONLY`, `GOMCP_AUDIT_REQUIRED` or `GOMCP_AUDIT_MIGRATE`
  values prevent startup. After work finishes, run
  `sudo systemctl restart gomcp-calls.service gomcp.service` with the stock units.
- **New service account.** After work finishes, run
  `sudo systemctl stop gomcp.service gomcp-calls.socket gomcp-calls.service` before reinstalling
  with `--user`.
- **Credentials.** On systemd 247 and later, `LoadCredential` supplies the token from a root-only
  file. On older systemd the installer gives the service user ownership and mode 0400.
  The environment file is root-only (0600).
- **Custom units.** By default a modified unit keeps its worker in the transport's control group.
  To use the separate worker, give both units matching OS restrictions, credentials, tool and audit
  settings, then explicitly set `GOMCP_CALL_SOCKET=/run/gomcp-calls/worker.sock` in both services.

</details>

## Development

```sh
make test     # go test -race ./...
make lint     # formatting, module tidiness and go vet
make dist     # build release archives and SHA256SUMS
make help
```

Open pull requests against `dev`. CI tests Linux, macOS and Windows and cross-builds the release
platforms. Releases come from version tags on `main`. See the [release guide](docs/releasing.md)
for branch rules and the release process.

## License

[MIT](LICENSE)
