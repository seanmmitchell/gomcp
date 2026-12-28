# gomcp

gomcp gives a [Model Context Protocol](https://modelcontextprotocol.io) client a shell, file access
and a view of the host's health, processes, services and logs. It runs on the host as a single
Go binary. Connect over SSH from Claude Code or over streamable HTTP from Open WebUI and other clients.

> **Shell access.** A client can run commands with the service account's permissions, including
> any passwordless sudo access. Use a host and network you control. Restrict HTTP access with a
> firewall and protect the bearer token like an SSH key. Use `--read-only` for inspection.

[Install](#install) · [Connect a client](#connect-a-client) · [Tools](#tools) ·
[Sessions](#stateful-mode-sessions) · [Background jobs](#background-jobs) ·
[Audit log](#audit-log) · [Configuration](#configuration) · [Application specification](docs/application.md)

## Install

Download and extract the [release archive](https://github.com/seanmmitchell/gomcp/releases)
for the **host running gomcp**. Releases cover Linux (amd64, arm64, armv7, 386), macOS and
Windows (amd64, arm64), and FreeBSD (amd64). Linux supports the full tool set. On other systems
the shell and file tools work, while host inspection depends on the utilities available.

For releases built with provenance attestations, verify the downloaded archive before
extracting it. Replace `ARCHIVE` with the path to your ZIP or tarball.

```sh
gh attestation verify ARCHIVE --repo seanmmitchell/gomcp
```

To install the latest tagged release with Go, run
`go install github.com/seanmmitchell/gomcp/cmd/gomcp@latest`. This README describes the
code in its checkout. If you installed a release, use the README at its tag and run
`gomcp tools` to see its tool set. To build this checkout, use Go 1.27.5 or later and run
`make build`. The binary is `bin/gomcp`.

## Connect a client

Stdio accepts one JSON message per line. Malformed JSON or nesting beyond 1,000 levels
produces a parse error (`-32700`). An undecodable JSON-RPC envelope returns an invalid
request error (`-32600`). The next line can continue the session.

### Claude Code over SSH

Copy the extracted binary to the remote user's home directory and register the SSH command on
your client machine. SSH authenticates the client and carries MCP over standard input and output.

```sh
scp ./gomcp my-vm:gomcp
claude mcp add my-vm -- ssh -T -o BatchMode=yes my-vm ./gomcp
```

### Open WebUI or another HTTP client

HTTP defaults to the listen host, the machine hostname and loopback names. For IP addresses,
the Host header can use either the configured or canonical spelling. A scoped IPv6 URL
uses `%25` before the interface zone. Clients can omit that zone from the Host header.
A wildcard bind includes local interface addresses. Set `--allowed-hosts` to replace this list, including
any DNS aliases or browser origins you intend to use. Supply hostnames without schemes.
On `/mcp`, an HTTP or HTTPS Origin must have a listed hostname when present.
Host and Origin comparisons ignore one trailing DNS dot. Origin accepts an optional port from 0 to 65535.
The SDK also enforces a loopback Host on loopback connections.

On a Linux host with systemd, run the installer from the extracted release directory. Replace
`localadmin` with the service account, `192.0.2.10` with the server's address and `192.0.2.20`
with the client's address. The installer generates a token. Its `--allow` rule permits loopback
and the specified client addresses on that port.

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
Each tool returns plain text with a default content budget of 100,000 bytes. Clipped results
can include an omission marker. Run `gomcp tools` to see which tools your configuration enables.

The linked tool names open their specifications. The descriptions below reproduce the MCP
`tools/list` text for a stateful server with `bash -lc`, SQLite auditing, all tools enabled
and default limits. The main shell entry describes a non-root Unix host with `timeout` installed.
The Windows shell description follows in an expandable section. Other configurations can
advertise different descriptions.

In **stateful mode**, every tool also accepts `session`, the ID returned by `session_start`.
It is required except on `guest_health`, `session_start` and `session_list`, where it is optional.
Stateless mode has no `session` parameter.

### Host inspection

If Linux omits `MemAvailable`, `guest_health` shows total RAM and marks availability
unknown. Only a measured value can trigger the low-memory warning.

When socket helpers are installed but fail, `network_info` includes a diagnostic in the
sockets section. A successful fallback still supplies the listing.

| Tool | Description | Optional parameters |
| --- | --- | --- |
| [`guest_health`](docs/tools/guest_health.md) | One-call health check of this host: OS, kernel, uptime, load, memory, swap, disk usage of /, open sessions, running background jobs, active MCP calls and their processes, failed systemd units, clock sync, the server's user and sudo access, and warnings for anything that looks wrong. Start here when asked how the machine is doing. | None |
| [`list_processes`](docs/tools/list_processes.md) | List running processes (from ps) with PID, parent, user, CPU and memory use, resident size, elapsed time and command line, sorted by CPU by default. Filter by user or command text. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `filter`, `sort`, `limit`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`service_status`](docs/tools/service_status.md) | Status of a systemd service (state, enablement, main PID, restarts, memory, recent log lines), or with no name a list of services, running and failed by default. Falls back to `service` on hosts without systemd. Read-only: start, stop and restart through bash. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `name`, `state`, `lines`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`journal`](docs/tools/journal.md) | Read recent systemd journal entries (journalctl), optionally for one unit, a time window, a minimum priority or a message pattern. Without journald it reads /var/log/syslog or /var/log/messages instead. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `unit`, `lines`, `since`, `until`, `priority`, `grep`, `match_lead_and_tail_whitespace`, `boot`, `kernel`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`network_info`](docs/tools/network_info.md) | Network view of this host: interfaces with their addresses, MAC and MTU, routes, DNS resolvers, and listening sockets with their processes (ss), or all connections. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `sockets`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`list_packages`](docs/tools/list_packages.md) | List installed packages and their versions from the system package manager (dpkg, rpm, pacman, apk or Homebrew, whichever is present). Filter by name to check whether a tool is installed. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `filter`, `limit`, `title`, `background`, `background_on_timeout`, `timeout` |

When `systemctl status` or `service` reaches its 30-second limit, `service_status` marks
the output as potentially incomplete, even if the helper returned no text.

If `systemctl show` exceeds the output limit, `service_status` returns an error. Narrow
the unit glob or raise `--max-output` to retrieve complete properties.

The `journal` syslog fallback rejects unit globs. Supply a literal unit name or use a host with `journalctl`.

With `journal` and `grep`, exit status 1 from `journalctl` succeeds only for empty output
or the standard `-- No entries --` marker. Other diagnostics return a tool error.

### Files and directories

Paths accept `~`. Relative paths start in the service user's home directory, or the working
directory of a shell-enabled session. On Windows the file tools accept local paths only.

The `find_files`, `search_text` and `list_packages` tools reject malformed globs even
when the syntax error follows a wildcard.

For small output budgets, `read_file` reserves at most half for the footer. Large line
limits can extend through the end of the file.

Before appending, `write_file` checks that the opened file still matches the resolved
target. If they differ, it refuses the append.

File tools run with the service account's permissions. On Unix, use `sudo -n` through `bash`
to inspect a root-only file. For repeated searches or paged reads, the service account can
make a private copy in its working directory and pass the printed path to the file tools.

```sh
copy=$(mktemp ./report.XXXXXX) && sudo -n cat -- /root/report.txt > "$copy" && printf '%s\n' "$copy"
```

Remove the copy after use.

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| [`read_file`](docs/tools/read_file.md) | Read a text file, a range of lines at a time (offset/limit). The result ends with a note giving the next offset when more lines remain. Binary files are refused: use file_info, or bash with xxd. File access uses the server account's permissions. Use bash with sudo for root-only files. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `path` | `offset`, `limit`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`write_file`](docs/tools/write_file.md) | Write text to a file (or append to it), and create missing parent directories. The file is written in place: it keeps its owner, mode, ACLs and links, and programs that have it open see the new content (a narrower mode does not shut them out). A failed write (disk full, quota, size limit) leaves the old content, or says if it could not put it back; a failed append says how much of the text it added, which stays. A crash or kill during the write can leave a mix of old and new, and readers can see a partly written file. Files in /proc, /sys and similar are opened with O_TRUNC and written at once, and so is a file on a FUSE mount that refuses in-place writes (mountpoint-s3, rclone mount without a VFS cache), which a failed write there can leave short (on macOS and FreeBSD only when bash or --audit-log-details is enabled). A symlink is written through: its target changes, the link stays. Only regular files can be written. For a small change to an existing file use edit_file instead. | `path`, `content` | `append`, `mode` |
| [`edit_file`](docs/tools/edit_file.md) | Replace exact text in a file and return a unified diff of the change. old_text must match the file exactly (whitespace included) and occur exactly once, unless replace_all is set; read the file first. Set dry_run to preview the diff without writing. The file is written in place, as write_file does: it keeps its owner, mode, ACLs and links, and a failed write (disk full, quota, size limit) leaves the old content, or says if it could not; a crash or kill during the write can leave a mix of old and new. If the file changes between the read and the write, the edit fails instead of overwriting the change. Files with CRLF line endings match old_text written with LF. | `path`, `old_text`, `new_text` | `replace_all`, `dry_run` |
| [`list_directory`](docs/tools/list_directory.md) | List a directory's entries with type and permissions, size, modification time and symlink targets, sorted by name. Directories end in /. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | None | `path`, `all`, `limit`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`file_info`](docs/tools/file_info.md) | Describe a path without reading it whole: type, size, permissions, owner, modification time, symlink target, and for files whether they are text (with a line count) or binary (with a guessed content type). For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `path` | `title`, `background`, `background_on_timeout`, `timeout` |
| [`find_files`](docs/tools/find_files.md) | Find files and directories under a path by name glob, type and depth, like find(1). /proc, /sys and /dev are skipped. Unreadable directories are counted, not fatal. The list stops at limit, or when it fills the output. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | None | `path`, `name`, `type`, `max_depth`, `ignore_case`, `limit`, `title`, `background`, `background_on_timeout`, `timeout` |
| [`search_text`](docs/tools/search_text.md) | Search the lines of a file, or of every text file under a directory, for a regular expression, like grep -rn. Returns path:line: text, and stops at max_results or when the matches fill the output. Binary files, files over 32 MiB and /proc, /sys and /dev are skipped; a single file over 32 MiB is refused (use bash with grep). For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. | `pattern` | `path`, `glob`, `ignore_case`, `literal`, `match_lead_and_tail_whitespace`, `max_results`, `title`, `background`, `background_on_timeout`, `timeout` |

<details>
<summary>File writes and path handling</summary>

In-place writes preserve the file's identity, ownership and links. Existing readers may see
partial updates, and a crash can leave mixed content. After a failed replacement, gomcp tries to
restore the old content and reports if restoration failed. A failed append reports how much it
added. Permission or close errors can occur after the bytes were written. Inspect the file
before repeating a write or append. `edit_file` checks for concurrent changes before writing.

Kernel files and FUSE mounts that refuse in-place writes can require truncation, so a failed
write can leave a short file. On macOS and FreeBSD the FUSE fallback requires `bash` or
`--audit-log-details`. The `--read-only` flag disables `write_file` entirely.
On Linux a write may wait for an NFS or SMB lease holder to release the file.

FreeBSD requires kernel support for `F_KINFO` when private-state checks apply. File tools
refuse an opened path they cannot verify in that mode. Recursive searches count
unverified subdirectories as unreadable in their summaries.

Windows file tools reject UNC shares, mapped network drives, device paths and links or junctions
to nonlocal volumes. A target can change between a path check and the open. The shell uses the
service account's normal filesystem access.

</details>

### Shell and background jobs

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| [`bash`](docs/tools/bash.md) | Run a shell command with `bash -lc` and return its combined stdout and stderr, followed by the exit code. Each call is a non-interactive shell that starts in your session's working directory with the variables your session exported. A foreground result with an exit code keeps shell state for the next call: cd, export, unset and `source venv/bin/activate` carry over, like one terminal (shell variables that are not exported, functions, aliases and shell options do not), and the result says when the session's directory changed. cwd runs one call elsewhere without moving the session. stdin is empty. Use sudo for root. At a foreground hard timeout (default 15m, max 24h) the command's process group gets SIGTERM, then SIGKILL 2s later. Root processes get neither, except that sudo passes the SIGTERM on to the command it started: processes that command started, and one that ignores SIGTERM, can keep running as root, so wrap long root commands as `sudo timeout -k 5 <secs> cmd`. Long output is elided from the middle. Prefer background: true, especially for long-running or interactive commands. The command becomes a job (in tmux when installed, so a person can watch) that you read with job_output, type into with job_input and stop with job_kill. Omit background_on_timeout for a job ID after 15s if Bash is still running and its timeout fits the job limit. The deadline stays the same and stdin stays closed. Cancelling Bash before handoff stops it. Cancelling job_output leaves the job running. Recover its ID with job_list. Set background_on_timeout explicitly to wait until the execution timeout and then stop (false) or continue as a job (true). The default for extending the timeout is false. For foreground limits under 8h, 1d or 3d it grants another 1d, 3d or 7d respectively, subject to the server's job maximum. At 3d and above or if the cap leaves no extra time, the command stops. An immediate job is stopped after 7d, or after timeout seconds. Use timeout -1 for no limit. Prefer the dedicated tools (read_file, edit_file, search_text, wait_for, journal, ...) when one fits. | `command` | `cwd`, `timeout`, `title`, `background`, `background_on_timeout` |
| [`job_list`](docs/tools/job_list.md) | List background jobs across sessions and connections with id, title when supplied, state, exit code, age, time limit, working directory and command, plus the tmux command a person can use to watch each one. | None | None |
| [`job_output`](docs/tools/job_output.md) | Read new output from a background job started or handed off by bash or a native tool, with its state and exit code once it ends. Include its title alongside the id on each read. Each call continues where the last one stopped; offset rereads. wait and wait_for block until output arrives, a pattern such as a prompt appears, or the job ends. screen returns the visible terminal of a tmux job. | `id` | `title`, `offset`, `wait`, `wait_for`, `match_lead_and_tail_whitespace`, `screen`, `max_bytes` |
| [`job_input`](docs/tools/job_input.md) | Send input to a running background job, as typed at its terminal: a line of text (Enter is pressed after it unless no_enter) and/or keys such as C-c (sent without Enter). Drives REPLs, msfconsole, ssh, database shells and prompts. Returns the job's reply, waiting up to wait seconds or until wait_for matches. | `id` | `input`, `keys`, `no_enter`, `wait`, `wait_for`, `match_lead_and_tail_whitespace` |
| [`job_kill`](docs/tools/job_kill.md) | Send a signal (TERM by default) to a background job's whole process group and report whether it ended. remove also deletes a finished job's session and output. To interrupt a program gently use job_input with keys ["C-c"]. | `id` | `signal`, `remove` |

<details>
<summary>Windows shell description with Git Bash</summary>

| Tool | Description |
| --- | --- |
| [`bash`](docs/tools/bash.md) | Run a shell command with `bash -lc` and return its combined stdout and stderr, followed by the exit code. Each call is a non-interactive shell that starts in your session's working directory with the variables your session exported. A foreground result with an exit code keeps shell state for the next call: cd, export, unset and `source venv/bin/activate` carry over, like one terminal (shell variables that are not exported, functions, aliases and shell options do not), and the result says when the session's directory changed. cwd runs one call elsewhere without moving the session. stdin is empty. Use sudo for root. At a foreground hard timeout (default 15m, max 24h) the command and its children are killed. Long output is elided from the middle. Prefer background: true, especially for long-running or interactive commands. The command becomes a job (in tmux when installed, so a person can watch) that you read with job_output, type into with job_input and stop with job_kill. Omit background_on_timeout for a job ID after 15s if Bash is still running and its timeout fits the job limit. The deadline stays the same and stdin stays closed. Cancelling Bash before handoff stops it. Cancelling job_output leaves the job running. Recover its ID with job_list. Set background_on_timeout explicitly to wait until the execution timeout and then stop (false) or continue as a job (true). The default for extending the timeout is false. For foreground limits under 8h, 1d or 3d it grants another 1d, 3d or 7d respectively, subject to the server's job maximum. At 3d and above or if the cap leaves no extra time, the command stops. An immediate job is stopped after 7d, or after timeout seconds. Use timeout -1 for no limit. Prefer the dedicated tools (read_file, edit_file, search_text, wait_for, journal, ...) when one fits. |

</details>

By default, `bash` returns a job ID if the command is still running after 15 seconds.
Where listed, `background: true` starts a job immediately. `background_on_timeout: true`
lets eligible work continue as a job when its foreground `timeout` (in seconds) expires.
Use `job_output` to collect the result. [Background jobs](#background-jobs) explains limits,
interactive input and what happens at a deadline.

### wait_for

| Tool | Description |
| --- | --- |
| [`wait_for`](docs/tools/wait_for.md) | Wait until one condition holds, instead of polling with sleep in bash: a systemd service reaches a state, a TCP port opens (or closes), a URL returns the expected status (and text), a file appears or gains a line matching pattern, the journal of a unit logs a line matching pattern, or a background job ends or prints a line matching pattern. A job pattern watches new lines. Set existing: true for a marker the job may already have printed, including output returned at launch. Give exactly one of service, port, url, file, journal or job. Returns as soon as the condition holds, with how long it took; a timeout is an error that reports the last thing seen. Timeout 1m by default, at most 2h. port and url connect only to this host (localhost and its own addresses); any other destination is refused at once. For long operations, set background: true and read the result with job_output. Set background_on_timeout to hand off at the foreground timeout. |

For file patterns, `wait_for` skips the rest of a line already in progress when a wait
starts. If it cannot read the initial line boundary, the wait returns an error.
Use `existing: true` to include earlier text.

Choose exactly one condition. Each also accepts `timeout` (seconds), `title`, `background` and
`background_on_timeout`. The journal condition also requires `pattern`.

| Choose one parameter | Condition | Additional parameters |
| --- | --- | --- |
| `service` | A systemd unit reaches the requested state. | `state` defaults to `active`. |
| `port` | A TCP port accepts connections. A bare port uses loopback. | `closed` waits for a refused connection. |
| `url` | An HTTP GET returns a matching response (any 2xx by default). | `status` selects a status code, `contains` matches body text, and `insecure` accepts an unverified TLS certificate. |
| `file` | A file exists, or a line in the file matches a regular expression. | `pattern` watches new lines. `existing` includes earlier lines. |
| `journal` | A unit's journal message matches a regular expression. The first poll includes a brief lookback. | `pattern` is required. |
| `job` | A job ends, or its output matches a regular expression. | `pattern` watches new output and requires `job_output`. `existing` includes earlier output. |

For example, `{"job":7,"pattern":"^X-DONE rc=0$","existing":true,"timeout":30}` searches
from the beginning of the job log, including output returned at launch, then waits up to
30 seconds for a match. It leaves the `job_output` read position alone. Timing out leaves
the job running. If the job ends before a match, the error includes its final status and
a short excerpt from the end of its output. Job patterns skip lines over 8 MiB.

`wait_for`, `search_text`, `journal` (`grep`), and the `wait_for` argument on `job_output` and
`job_input` accept `match_lead_and_tail_whitespace`. Omit it or pass `"auto"` to find
occurrences with or without the literal whitespace around the query. Pass `true` to
require the supplied padding or `false` to search with the query padding removed. With
`false`, searching for `DONE` still finds a line containing ` DONE `. Spaces inside a
pattern, regex escapes such as `\s`, and whitespace-only searches keep their meaning.
When `wait_for` watches a job, both `beat 40$` and `beat 40\s` can match the same
completed line. An explicit `\r\n` matches a CRLF ending. For `job_output` and
`job_input`, the regex runs on a terminal-cleaned window where CRLF becomes LF.

`--wait-mode` (`GOMCP_WAIT_MODE`) controls where port and URL waits can connect. Set the
comma-separated list for `allow` or `block` with `--wait-targets` (`GOMCP_WAIT_TARGETS`).

| Mode | Reachable destinations |
| --- | --- |
| `local` (default) | Loopback and this host's active interface addresses. |
| `allow` | Local addresses plus listed IPs, CIDRs or hostnames. A listed hostname permits all its addresses. `*` permits any destination. |
| `block` | Any address outside the listed IPs and CIDRs. A blocked address takes precedence even on this host. A hostname is refused if any of its addresses is blocked. |
| `open` | Any destination. |

```sh
gomcp serve --wait-mode allow --wait-targets 192.0.2.0/24,db.example.com
gomcp serve --wait-mode block --wait-targets 169.254.169.254,fd00:ec2::254
```

For IPv4-mapped IPv6 targets, use `/96` or longer. Write an IPv4 network directly as
`192.0.2.0/24` or use `::ffff:192.0.2.0/120`.

The deprecated `--wait-hosts` and `GOMCP_WAIT_HOSTS` still work. A legacy list alone selects
`allow`. When migrating that list to `--wait-targets`, also set `--wait-mode allow` to keep
the same reach. An explicit mode takes precedence, and `--wait-targets=` clears inherited targets.
The policy applies to the connection and each redirect. DNS lookups can leave the host even
when the connection is refused. [Network policy details](docs/tools/wait_for.md#network-policy)

### Sessions and audit history

The three `session_*` tools are available in stateful mode. `audit_log` is available when
auditing is enabled. For these tools, the table includes the stateful `session` parameter explicitly.

| Tool | Description | Required parameters | Optional parameters |
| --- | --- | --- | --- |
| [`session_start`](docs/tools/session_start.md) | Start a session and get its id. Call it before anything else, and pass the id as session to every other tool: it groups your calls in the audit log, and cd and export/unset in its bash calls carry over to its later calls. The session gets its own workspace directory, where its first bash call starts and relative paths resolve. Start one per task or topic (and one per parallel line of work or subagent); close it with session_close when the task is done. | `topic` | `session` |
| [`session_list`](docs/tools/session_list.md) | List the open sessions, most recently used first, with id, age, last use, client, working directory and topic, from this and earlier connections. Use it to find your session again. id shows one session in detail. | None | `id`, `all`, `session` |
| [`session_close`](docs/tools/session_close.md) | Close your session (the session argument) when its task is done: later calls with its id fail, and the variables it kept are deleted. Its workspace is kept unless it is empty, and its background jobs keep running (job_kill stops them). Sessions unused for a while are closed on their own. | `session` | None |
| [`audit_log`](docs/tools/audit_log.md) | Search the audit log of tool calls made on this host by any MCP client, in this or earlier connections: when, which tool, arguments, success, duration and client. Use it to see what was already done or changed here before acting. id shows one call in full with its output. A call is recorded when it starts: one without a result is RUNNING, INTERRUPTED when gomcp stopped during it, or UNFINISHED when that cannot be told. It shows the arguments and output of every client's calls. | `session` in stateful mode | `id`, `tool`, `since`, `failed`, `contains`, `host`, `in_session`, `limit`, `before_id` |

`--read-only` disables `bash`, all four `job_*` tools, `write_file`, `edit_file` and `session_close`.
Disabling `bash` individually also disables the job tools. Read-only tools advertise the MCP
`readOnlyHint` to clients.

## Stateful mode: sessions

By default each shell call starts fresh. With `--mode stateful`, gomcp can save the working
directory and exported variables between calls when `bash`, `sh`, `dash` or `ash` takes the
command through `-c`, as in `bash -lc`.

1. Call `session_start` with a topic, such as `{"topic":"build the API"}`. With `bash` enabled,
   the session starts in a private workspace under `~/gomcp-workspaces/<id>`.
2. Pass the returned ID as `session` on subsequent calls. A completed foreground call in a
   supported shell can carry `cd`, `export` and `unset` into the next call. Use `cwd` for a
   one-off working directory. A background job inherits a snapshot of the session's shell state.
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
saved. Other shells, including `ksh` and PowerShell, start each call in the session directory
and discard shell changes afterward. On Windows, use a supported MSYS2 or Cygwin shell such
as Git Bash for persistence.

Sessions live under `<data-dir>/sessions` and survive restarts. Exported values, which may include
tokens, are stored in private files (0600 on Unix). Concurrent updates from separate server
processes can overwrite one another. The idle timer starts after the last active call finishes
and uses the limit of the server that created the session. Expiry requires a stateful server
running against that data directory.

On a server without `bash`, sessions group calls in the audit log. Relative paths resolve against
the service user's home. A server with `--read-only` closes sessions by idle expiry.

</details>

## Background jobs

Background logs have no size cap. When space permits, `job_list` and `job_output`
stream reads warn at 1 GiB.
Remove finished jobs with `job_kill` and `remove: true` to reclaim space.

### When a command takes longer than expected

Call `bash` with `{"command":"make build","title":"Build the project","timeout":600}`.
A quick build returns its output and exit code. After 15 seconds, a build still running
returns a job ID. The same process keeps running with its original 10-minute limit, measured
from launch. If you cancel the Bash call before handoff, gomcp stops the command.

During the wait for automatic handoff, gomcp keeps output in memory up to the foreground output
budget. Only a handoff creates a visible job and starts its log. The log includes
the buffered output, with an omission marker if the middle was clipped, and
subsequent output. Pattern waits skip the marker and any lines cut by it.
Use `background: true` to log everything from launch.

Use `job_output` with the returned ID. A reply showing `running` and `output wait expired`
means the read reached its limit. Cancelling a pending read also leaves the job running
and preserves its read position. Use `job_list` to recover a lost ID and `job_kill` to
stop the work. Check `audit_log` for the original call before retrying.
If the table would be clipped, `job_list` shows the newest IDs first in a compact
list. Short `job_output` replies prioritize job state and read timeouts over titles.
If only the status fits, the next poll can still read the pending output.
If the shell exits while children in its group still hold the output pipe,
an automatic job can show `running (draining output)`. Its deadline and
`job_kill` still apply during that wait.

On Unix, if a signal ends the process gomcp waits for directly, Bash reports
the signal and a shell-style exit code, for example `[killed by SIGTERM] [exit code 143]`.
Pipe jobs retain that distinction. A shell or tmux wrapper can also return 143
on its own, so gomcp never infers a signal from an exit code alone.

Set `--job-handoff` or `JOB_HANDOFF` to a wait of at least `5s`. Positive waits
below `5s` fall back to the `15s` default. Use `0`, `0s` or `none` to disable early
handoff and wait for completion or the execution timeout.
Early handoff requires `job_list`, `job_output` and `job_kill`,
an output budget of at least 23 bytes for a complete job ID,
an execution timeout longer than the wait and a job maximum that covers that timeout.
Passing `background_on_timeout` as either boolean waits for the execution deadline.
Use `false` for a hard stop or `true` to request [extra time](#continue-a-foreground-command-at-its-timeout).
When omitted, the server's `--background-on-timeout` setting still controls any extension.

### Start a job immediately

For a long or interactive command, call `bash` with `{"command":"make build","background":true}`.
Check the launch reply for a prompt. It includes initial output and advances the job's read
position. To wait for a later prompt, pass the job ID and a `wait_for` expression to
`job_output`. Use `job_input` to answer and `job_kill` to stop the job.

Give a shell or native tool job a short `title` describing its purpose, such as
`Build the container image`. Include the same title when fetching output so clients can show
it in the call's input while they wait.

```json
{"id":79,"title":"Build the container image","wait":30}
```

Full `job_list` and `job_output` replies show the saved title even after reconnecting. For a job started
without a title, a title supplied on a read applies only to that read. Keep commands and
credentials out of titles. In Open WebUI's Native mode, admins can also enable **Settings →
Features → Tool Call Labels** for model-generated captions on collapsed calls.
[Open WebUI configuration](https://docs.openwebui.com/reference/env-configuration/#enable_tool_call_labels)

For tmux jobs, `job_input` sends long text in UTF-8 chunks before Enter and named keys.
If a later chunk fails, earlier text may already have reached the job.

On Unix, shell jobs use tmux when available unless the pipe backend is selected. Windows uses
the pipe backend. For tmux jobs, run the attach command shown by `job_list` as the service
user. For example, `tmux -L gomcp attach -t '=gomcp-3'` attaches to job 3 on the default socket.
Detach with `Ctrl-b d`. The pipe backend captures output and accepts lines of input without a terminal.
Job records and logs live under `<data-dir>/jobs`. When a job starts, gomcp prunes older jobs
that it can confirm have finished, keeping the 50 most recent finished jobs at that check.

For pipe jobs, `job_input` refuses `C-d` while a write is pending. Retry after the job
reads its earlier input. Once stdin closes, later keys in the same call and subsequent
input are rejected. Use `job_kill` to signal a job after closing stdin.

Commands started with `background: true` default to seven days. Set `timeout` in seconds or use
`-1` to request no limit. `--job-max-timeout` caps the total runtime. A shell-enabled `gomcp serve` checks for overdue jobs every minute.
On Unix it sends TERM and escalates to KILL after ten seconds if needed. On Windows it
stops handed-off shell commands through their recorded Windows job object. For jobs
without a recorded object, it tries to stop the process tree and falls back to stopping
the parent if that fails.

### Continue a foreground command at its timeout

Pass `{"command":"make build","timeout":60,"background_on_timeout":true}` to `bash`. If the build
finishes within a minute, you get its output and exit code. Otherwise you get a job ID for the
same build and its expiry. A job handed off this way keeps its original closed stdin. Start an
interactive job with `background: true` so it can receive input.

When an extension is granted without early handoff, gomcp starts the log and checks
retention at launch. The command can appear in `job_list` during the foreground wait.
If it finishes inline, gomcp reads the log at shell exit and removes the job record.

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
on completion. Native tool jobs and foreground handoffs require `job_output`. An immediate
background shell can still launch with that tool disabled. With `background: true`, `wait_for`
keeps its condition timeout (one minute by default), even if the job has a later expiry.
A foreground wait that hands off can extend up to `--wait-max-timeout`. An inline
`wait_for` on a job ID alone can observe completion with `job_output` disabled. External helpers
retain their own time limits.

A background pipe job can appear as finishing while its owner records the exit code.
Other processes retain the job during that interval.

### Recovering after an MCP server restart

With auditing enabled, a call accepted by the execution worker can finish after a transport
restart or stdio disconnect. `guest_health`, `audit_log` and `session_list` run in the transport
itself. To cancel active work, send an MCP cancellation on its stdio connection or close the
original HTTP request while the transport is running.

1. Reconnect to the same host, data directory and audit database. Call `guest_health` to see
   active calls and jobs. Use `session_list` to recover a stateful session's ID.
2. Find the call with `audit_log` using `tool` or `in_session`. Read its result by numeric `id`.
   For a background job, use `job_list` and `job_output`.
3. Check the receipt before retrying. gomcp never replays a command. If the execution process
   died, the unfinished receipt remains. `--audit-db off` disables receipt-based recovery.

With `--audit-db off`, a shell-enabled server uses a private worker so a handed-off
command can keep writing its log after a stdio disconnect. Reconnect with the
same data directory and use `job_list`. Disconnecting before handoff cancels
the unaudited foreground call.

The stock systemd units keep the worker in `gomcp-calls.service`. Restarting `gomcp.service`
preserves accepted work and pipe-job input. Standalone and stdio servers use a private child
process. A replacement can read its results, but only the original execution process owns pipe
input. See [systemd installation and upgrades](#systemd-installation-and-upgrades) for custom units.

## Audit log

gomcp records each tool call's host, client, arguments and start time, then adds the outcome,
duration and up to 65,536 bytes of output. SQLite is the default at `<data-dir>/audit.db`.
SQLite requires a plain path. URI query options, `file:` and `:memory:` are unsupported.
Use `audit_log` from MCP or run the CLI as the service user with the server's audit settings.

```sh
gomcp audit                              # last 24 hours, newest first
gomcp audit --tool bash --since 7d
gomcp audit --failed                     # includes unfinished calls
gomcp audit --session s1a2b3c4d5e6f
gomcp audit --id 42                      # one call and its retained output
```

The CLI validates `--since` before opening the database. With `--id`, the duration must
still be valid but does not filter the result.

The MCP tool searches the last seven days by default. It returns 50 matches per page (maximum
1,000). If the footer gives a `before_id`, repeat the same filters with that cursor. A record
without a result shows `RUNNING` while its execution process is alive, `INTERRUPTED` when it
has exited, or `UNFINISHED` when gomcp cannot determine its state.

With auditing enabled, gomcp records calls refused during shutdown even when the tool
would normally run in the call worker.

The server must open its configured audit database to start. Once running, it records calls on
a best-effort basis by default. Set `--audit-required` to refuse calls whose start cannot be
recorded. The `audit_log` tool remains available to inspect the database. `--audit-retention 90d`
prunes completed calls older than 90 days at startup and then every six hours. It keeps
unfinished receipts. Use `0` or `none` to keep all records. Surrounding whitespace is ignored.
On PostgreSQL, automatic pruning covers only the current host.

When the audit store opens, gomcp also checks a limited batch of activity files
for abandoned locks. Removing an abandoned file leaves its receipt available.
If a worker times out waiting for cleanup, it keeps the recorded call and can still
save its result. Other processes may see the call as `UNFINISHED` while it runs.

<details>
<summary>Audit privacy and storage failures</summary>

The audit database can contain commands, file contents, tokens and output from every client.
A server without `bash` withholds all output and errors, hides sensitive tool arguments,
disables `contains` searches and restricts file-tool access to its own state and audit files.
`--audit-log-details` grants access to those details and files. Other servers' data directories,
system logs and process listings can still expose data the service account is allowed to read.
The guard recognizes aliases of the jobs and sessions directories, and hard links to SQLite
files. Avoid exposing individual job logs, session files or nested directories through hard
links or separate mounts. Those aliases can escape the directory checks.
For a separate trust boundary, use a dedicated OS account with a private state directory. Check
its journal access and consider `--disable list_processes,service_status` where process command
lines are sensitive.

For an unknown tool or invalid arguments rejected before dispatch, gomcp attempts one audit
write with the tool name and reason. It omits the arguments and validation message. For
accepted calls, stored arguments and error text over 256 KiB retain up to 128 KiB from each
end. Audit displays escape control characters.

If optional auditing cannot record a start, the worker tries again with the completed call.
If writing a result fails after recording the start, the execution process retries from memory
(up to 1,000 pending results). A shutdown or sustained outage can leave the receipt unfinished.

</details>

<details>
<summary>Share a PostgreSQL audit database across hosts</summary>

For a remote database, use `sslmode=verify-full` and the DNS name on the server certificate
in both the owner and service DSNs. For example, a service credential could contain
`postgres://audit_writer@db.example.org/gomcp?sslmode=verify-full&sslrootcert=/etc/gomcp/ca.pem`.
Use `?` before the first query parameter and `&` before additional ones. Replace any
existing `sslmode` and `sslrootcert` values. Make the CA file readable by both services. Without an explicit SSL mode, the driver normally
prefers TLS but can fall back to plaintext.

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

**Upgrading from schema versions 1–3.** PostgreSQL migration 00004 adds `finished_at`
and builds a partial index in the same transaction. It holds an exclusive table lock while
scanning `tool_calls`, even when all existing timestamps are null. On a large shared store,
schedule this migration before rolling out new servers. Pause calls on all hosts for the
maintenance window. A host with `--audit-required` can refuse calls during a long wait.

To limit waits during an initial attempt, add `lock_timeout=1s statement_timeout=4s` to
the **owner's** keyword DSN, or append `?lock_timeout=1s&statement_timeout=4s` to a URL
(use `&` if it already has query parameters). The one-second limit applies separately to each lock
acquisition attempt. The four-second limit applies to each statement, including the index
scan. A timeout aborts the affected transaction. Keep hosts paused and resolve lock
contention after a lock timeout. If the scan exceeds the statement budget, increase that
budget for the maintenance window. Retry the migration and verify the schema before resuming
traffic. Databases already at version 4 do not repeat the scan.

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
the schema is current. By default the MCP tool searches only the local host in a shared
database. With `--audit-log-all-hosts`, an omitted `host` searches every visible host.
The CLI searches every visible host by default. Use `gomcp audit --host web01` to select one.

```sh
gomcp serve --audit-db postgres --audit-dsn-file /etc/gomcp/audit-dsn --audit-migrate=false
```

</details>

## Configuration

Run `gomcp serve -h` for every flag, its environment variable and its default. Command-line flags
override the environment. Use `JOB_HANDOFF=15s` for `--job-handoff 15s`. For other flags,
capitalize the flag, replace hyphens with underscores and add `GOMCP_`.
For example, `--wait-timeout 30s` is `GOMCP_WAIT_TIMEOUT=30s`.

| To configure | Flags | Default behavior |
| --- | --- | --- |
| Transport and authentication | `--http`, `--token-file`, `--token`, `--allowed-hosts`, `--tls-cert`, `--tls-key` | Stdio. HTTP requires a bearer token for `/mcp`. Requests to `/mcp` over loopback also need a loopback Host header. |
| HTTP limits | `--http-read-timeout`, `--http-max-connections`, `--http-max-connections-per-session` | Request read timeout `5m`. Up to 400 open TCP connections per listener. In stateful mode, up to 40 concurrent HTTP tool calls per GoMCP session ID. Additional valid calls for that session receive HTTP 429. |
| Available tools | `--read-only`, `--disable`, `--sudo`, `--wait-mode`, `--wait-targets` | Shell enabled. Inspection helpers run as the service user. Network waits target this host. |
| Foreground commands | `--shell`, `--timeout`, `--max-timeout`, `--job-handoff`, `--background-on-timeout` | Uses `bash -lc` when available. Bash returns a job ID after 15 seconds by default. Execution timeout is 15 minutes, capped at 24 hours. Extra time is opt-in. |
| Waits | `--wait-timeout`, `--wait-max-timeout` | Wait up to 1 minute, capped at 2 hours. |
| Jobs | `--job-backend`, `--tmux-socket`, `--job-timeout`, `--job-max-timeout` | Prefer tmux on socket `gomcp`. Jobs default to 7 days and can request an unlimited runtime. |
| Sessions | `--mode`, `--workspace-dir`, `--session-idle` | Stateless. Stateful sessions use `~/gomcp-workspaces` and expire after 7 idle days. |
| State and audit storage | `--data-dir`, `--audit-db`, `--audit-dsn-file`, `--audit-dsn`, `--audit-migrate` | Local SQLite with automatic migrations. Also supports PostgreSQL or `off`. |
| Audit policy | `--audit-required`, `--audit-retention`, `--audit-output`, `--audit-log-all-hosts`, `--audit-log-details` | Best-effort recording, unlimited retention, up to 65,536 output bytes per call. |
| Client instructions | `--name`, `--instructions`, `--instructions-file`, `--instructions-extra` | Report the name `gomcp` and describe the host, resources and service account on connection. |
| Results and logs | `--max-output`, `--log-level` | Use a 100,000-byte content budget per result and log at `info` on stderr. Truncation markers can add bytes. |

Use decimal integers for `GOMCP_MAX_OUTPUT` and `GOMCP_AUDIT_OUTPUT`. Keep comments
on separate lines. A malformed value requires an explicit flag override.

An absolute `XDG_STATE_HOME` puts state in `$XDG_STATE_HOME/gomcp`. Otherwise gomcp uses
`~/.local/state/gomcp` on Unix or `%LocalAppData%/gomcp` on Windows. Give the
service user a private directory. On Unix, gomcp checks ownership, permissions and links before
using its state, audit database and session workspaces. A service account without a home or
state directory needs an explicit `--data-dir`.

`gomcp tools` accepts configuration flags only. A positional argument stops the listing with exit status 2.

The CLI defaults to running helpers as the service user. The installer's example environment
enables `GOMCP_SUDO=true`. With `--sudo`, a non-root server with `sudo` installed uses
`sudo -n` for service status (`systemctl` or `service`), journal queries (`journalctl`)
and socket listings (`ss` or `netstat`). Limit passwordless
sudo rules to the inspection commands and arguments the service needs. If sudo permits the
`timeout` wrapper, gomcp uses it to stop the helper and its descendants. If the wrapper is
unavailable or sudo refuses it, gomcp runs the authorized helper directly.

Prefer credential files for the bearer token and PostgreSQL DSN. Help omits
`GOMCP_TOKEN` and `GOMCP_AUDIT_DSN` values. For values from the environment,
a direct value takes precedence over a file. With neither set, `gomcp serve` reads the
corresponding `token` or `audit-dsn` credential from systemd. For `gomcp audit` and
`gomcp audit migrate`, supply the DSN flag or environment setting when the database needs one.

### Systemd installation and upgrades

Use brackets for IPv6 listen addresses, for example `--listen '[::1]:8765'`.
The same rule applies to `GOMCP_HTTP` in a retained environment file.

For HTTPS, pass both `--tls-cert /etc/gomcp/tls.crt` and `--tls-key /etc/gomcp/tls.key`
to the installer. Use absolute paths without spaces and give the service account read
access. For an existing installation, edit `GOMCP_TLS_CERT` and `GOMCP_TLS_KEY` in the
kept environment file. Installer flags must match retained paths exactly, including
interior spaces or quotes. Alternatively, terminate TLS at a reverse proxy and bind gomcp
to loopback. The `--allow` firewall limits connections but leaves HTTP traffic unencrypted.

Edit `/etc/gomcp/gomcp.env` to configure an installed service. Unix release archives include
the [example environment file](https://github.com/seanmmitchell/gomcp/blob/dev/deploy/systemd/gomcp.env.example)
and [systemd units](https://github.com/seanmmitchell/gomcp/tree/dev/deploy/systemd) under `deploy/systemd/`.
Only the transport needs the HTTP token. `call-service` skips token file checks even when
it shares `GOMCP_HTTP` with the transport. Stdio warns about HTTP-only TLS keys.

Older environment files said every flag used the `GOMCP_` prefix. The installer
keeps existing settings on upgrade. Replace `GOMCP_JOB_HANDOFF` with `JOB_HANDOFF`
in those files. The server and call worker warn about the ignored name at startup.

**Upgrading from a release without `--job-handoff`?** Let active calls and jobs
finish before running the installer. It restarts the transport and keeps a running
worker. Immediately after installation, run `sudo systemctl try-restart gomcp-calls.service`
to update that worker. Until both versions agree on the new setting, forwarded calls
including `job_list` and `job_kill` fail with `call worker configuration differs from the MCP server`.

<details>
<summary>Shared hosts, upgrades and custom units</summary>

- **Shared host.** Set `GOMCP_MODE=stateful` for per-task workspaces. If the account has no
  writable home, set `GOMCP_WORKSPACE_DIR=/var/lib/gomcp/workspaces`. On a fresh install with
  no configured data directory, set `GOMCP_DATA_DIR=/var/lib/gomcp` as well. The stock units
  create `/var/lib/gomcp`. On an existing install, keep the data directory that contains the
  jobs and audit history.
- **Upgrade.** Let calls and jobs finish, rerun `sudo ./deploy/install.sh --user <service-account>`
  from the new release, then restart any running worker as described above. The installer replaces the
  installed units from the release templates and retains the token, environment file and firewall. `--force` replaces the environment file,
  `--allow` replaces the allow-list and `--no-firewall` removes the firewall.
  If the nftables service cannot restore the gomcp rules on startup or reload, its drop-in
  requests a stop of `gomcp.service`. Correct the rules before restarting gomcp.
  An installer-managed firewall follows the configured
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
  file. To use PostgreSQL auditing, set `GOMCP_AUDIT_DB=postgres` and put the DSN in a root-only
  `/etc/gomcp/audit-dsn`. When this file exists, the installer enables its credential in both
  services on each run. On older systemd the installer gives the service user ownership of the
  token file and sets its mode to 0400.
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

Open pull requests against `dev`. [CONTRIBUTING.md](CONTRIBUTING.md) covers review before
pushing and screenshots, and [LLM.md](LLM.md) is the guide for coding agents. CI tests Linux,
macOS and Windows and cross-builds the release platforms. Releases come from version tags on
`main`. See the [release guide](docs/releasing.md) for branch rules and the release process.

## License

[MIT](LICENSE)
