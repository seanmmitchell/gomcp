# gomcp

**gomcp** is a small [Model Context Protocol](https://modelcontextprotocol.io)
server in a single static Go binary. It gives a model a shell, file tools and
read-only views of the machine it runs on: health, processes, services, the
journal, the network and installed packages.

Copy one file to a VM, run it, and Claude Code (over SSH), Open WebUI or
any other MCP client can work on that machine. There is no Python, no virtualenv
and no runtime to install. It is built on the official
[MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk).

gomcp is MIT-licensed and public on [GitHub](https://github.com/seanmmitchell/gomcp).
Issues and pull requests are welcome; see [Development](#development).

> **Warning.** gomcp hands whoever can reach it a shell running as the service
> user. Usually that user has sudo, so it amounts to root on the machine. Use it on machines and
> networks you control. Keep the HTTP port behind a firewall, guard the token like an SSH
> key, or run it with `--read-only`.

## Tools

| Tool | What it does | Changes the host |
| --- | --- | --- |
| `guest_health` | One-call health check: OS, kernel, uptime, load, memory, swap, disk, failed units, NTP sync, sudo access, open sessions, running background jobs, active calls and their execution processes. Includes warnings | no |
| `bash` | Prefer `background: true` to start a [background job](#background-jobs). A foreground call returns combined output and the exit code. On a hard timeout (default 15 min, max 24 h) its process group gets SIGTERM, then SIGKILL 2 s later. When gomcp does not itself run as root, root processes get neither, except that `sudo` passes the SIGTERM on to its command, so wrap long root commands as `sudo timeout -k 5 <secs> cmd`. Set `background_on_timeout: true` to [continue an eligible foreground call as a job](#continue-a-foreground-command-at-its-timeout). | **yes** |
| `job_output` | New output of a background job since the last read, or from an offset. Can wait for a regex, or show the visible screen | no |
| `job_input` | Type a line, or send keys such as `C-c`, `Up` or `Enter`, to a running job, then return what it printed | **yes** |
| `job_kill` | Signal a job's process group (TERM by default) and optionally remove the job | **yes** |
| `job_list` | Background jobs with state, exit code, age, time limit, command and (stateful mode) session | no |
| `wait_for` | Wait, with a timeout, until a service is active, a port opens or closes, a URL returns 200 (or a given status or text), a line appears in a file, the journal or job output, or a job ends | no |
| `read_file` | Read a text file by line range. Refuses binary files | no |
| `write_file` | Write or append to a file and create parent directories. Writes in place: the file keeps its owner, mode, ACLs and links, and programs that have it open see the new content (a narrower `mode` does not shut them out). A failed write (disk full, quota, size limit) leaves the old content, or says if it could not put it back; a failed append says how much of the text it added, which stays. A crash or kill during the write can leave a mix of old and new, and readers can see a partly written file. Files in `/proc`, `/sys` and similar kernel file systems are opened with `O_TRUNC` and written at once. So is a file on a FUSE mount that refuses in-place writes (mountpoint-s3, rclone mount without a VFS cache), so a failed write there can leave it short; on macOS and FreeBSD only while bash is enabled (without it such a write fails). A file that a lease holder (an NFS or SMB client) has open is written once it lets go, waited for up to 15 seconds past `fs.lease-break-time` in all, per call | **yes** |
| `edit_file` | Replace exact text, unique unless `replace_all`. Handles CRLF files. Returns a unified diff of the change; `dry_run` shows the diff without writing. Writes in place like `write_file`, and fails instead of overwriting a change made since the read | **yes** |
| `list_directory` | Entries with mode, size, mtime and symlink targets | no |
| `file_info` | Type, size, mode, owner, mtime, link target, text/binary, line count | no |
| `find_files` | Find by name glob, type and depth, like `find`. Stops at `limit` or when the output is full | no |
| `search_text` | Regex search through files, like `grep -rn`. Skips binary and large files; stops at `max_results` or when the output is full | no |
| `list_processes` | `ps`, sorted by CPU, memory, PID or age, with a filter | no |
| `service_status` | One systemd unit in detail, or a list of running and failed services | no |
| `journal` | `journalctl` by unit, time window, priority and pattern. Falls back to syslog | no |
| `network_info` | Interfaces, routes, DNS, and listening sockets with owning processes | no |
| `list_packages` | Installed packages from dpkg, rpm, pacman, apk or Homebrew | no |
| `audit_log` | Search the [audit log](#audit-log) of past tool calls on this host by tool, age, text, failure or session; show one call in full | no |
| `session_start` | [Stateful mode](#stateful-mode-sessions) only: start a session for a topic; returns its id and workspace | no |
| `session_list` | Stateful mode only: the open sessions with age, last use, client, working directory and topic, or one in detail | no |
| `session_close` | Stateful mode only: close a session, deleting the variables it kept, and remove its workspace if empty | **yes** |

Every tool returns plain text, capped at 100 kB by default with the middle elided.
The read-only tools carry the MCP `readOnlyHint`, so clients can auto-approve them.
On connect, the server sends the model a short description of the host it is on:
OS, vCPUs, RAM, disk, user and sudo access.

Paths may use `~`. Relative paths resolve against the service user's home directory, or in
[stateful mode](#stateful-mode-sessions) against the session's working directory.
The tools run with that user's rights. For root-only files, the model uses `sudo` through `bash`.
On Windows the file tools open only local paths: they refuse UNC shares (`\\server\share`), drive
letters mapped to shares and device paths (`\\.\`, `\\?\`, named pipes), which `bash` can still reach.
They also refuse a path through a symlink or junction that leads anywhere but a local drive or volume
(any user can make a junction to the named pipes) or that they cannot read, and `wait_for` checks the
path again before each look. A link that changes between that check and the open is not caught.

### Stateful mode: sessions

By default gomcp is stateless: every `bash` call is a fresh shell, so `cd` and `export` are lost
between calls and agents chain commands with `&&`. With `--mode stateful` it keeps sessions. An agent
first calls `session_start` with a topic and gets an id such as `s1a2b3c4d5e6f`, which it passes as
`session` to every other tool; they refuse a call without an open session (`session_start`, `session_list` and
`guest_health` need none). A session:

- groups the agent's calls for one task: the audit log records each call's session (`audit_log`
  with `in_session`, `gomcp audit --session`), and `job_list` shows the session that started each job;
- has a workspace of its own, `<workspace-dir>/<id>` (by default `~/gomcp-workspaces/<id>`, mode 0700),
  where its first `bash` call starts;
- keeps the working directory and the exported variables of its `bash` calls: `cd`, `export`, `unset`
  and `source venv/bin/activate` carry over to its later calls and to the background jobs it starts.
  The file tools resolve relative paths, and default to, its working directory. A call's `cwd` runs it
  elsewhere without moving the session. A `bash` result says when the call moved the session
  (`[session cwd: /srv/app]`) and when its state could not be saved. If the session's directory is
  removed, its next call starts in the workspace, says so, and moves the session to where it ends.

What does not carry over: shell variables that are not exported, functions, aliases, shell options,
traps and umask; exported variables without a value, and exported bash arrays. A call saves nothing
when its shell is killed (SIGKILL after a timeout's grace, or any timeout on Windows), replaced
(`exec`), or ended by an `EXIT` trap of the command's own followed by `exit`. A new session starts
afresh. For a whole interactive shell, run `bash` as a background job and drive it with `job_input`.

Each call is still a fresh `bash -lc`, so timeouts, process-group kills, `sudo` and jobs work as
before. It runs a fixed wrapper script that changes to the session's directory, sources the variables
the session exported, runs the command with `eval`, and when the command ends writes the working
directory and the exported variables for gomcp to compare with those it started with. The command is
an argument of the script, never part of it. For a background job, the wrapper changes directory and
loads a private snapshot of the session's variables before gomcp reports the job as started. The
job's timeout includes shell startup. Closing the session while a login profile is still waiting
for input cancels that launch. After restoring the snapshot, the wrapper uses `exec` to run the
configured shell with its login flag removed. This lets `job_kill` signals
reach the command. Functions and unexported variables from the login profile do not reach such a job. That
needs a POSIX shell (`bash`, `sh`, `dash`, `ash`): with another `--shell`, such as PowerShell on
Windows without Git Bash on `PATH`, each call starts in the session's directory and keeps nothing. On
Windows the shell must be an MSYS2 or Cygwin one, as Git Bash's are: gomcp quotes the wrapper's
arguments the way those read them.

Sessions live in `<data-dir>/sessions`, so the gomcp processes of one user and data directory (an HTTP
service and SSH sessions) share them, and they outlive restarts. Two calls of one session in different
processes that end at the same moment can lose one's variables: the last to finish wins. The
variables a session exported are kept with their values (tokens, say), mode 0600 in the private data
directory, until the session closes: with `session_close`, or after `--session-idle` (7 days) without
a call. The idle period starts when the last active tool call finishes. Each session keeps the idle
limit of the server that started it. Sessions expire while a stateful gomcp runs on that data directory: switching back to stateless leaves the variables
on disk until one does. Closing deletes them and removes the workspace if it is empty and none of the
session's background jobs still runs in it. If a job's status is unknown, cleanup waits until it can
confirm the job has ended. A workspace with files is kept, and background jobs keep
running. `session_list` shows the open sessions, most recently used first, and with `id` one session in
detail, with the names (never the values) of its variables.

Sessions group calls; they do not isolate them. Every session sees, and may stop, every job, and
`audit_log` shows every client's calls, as without sessions. On a server without `bash` sessions only
group calls: they get no workspace, relative paths resolve against the home directory, `session_list`
shows neither their directories nor their variables (unless `--audit-log-details`), and such a server
cannot close a session that a server with `bash` started. `--read-only` turns `session_close` off: those
sessions end by idle expiry.

### Background jobs

Prefer `background: true` for shell commands, especially builds, servers, interactive programs and commands of uncertain duration.
Omit `background` or set it to `false` for quick foreground results and for commands that need to update shell session state. `bash` with
`background: true` starts the command as a job and returns its ID and its first second of output.
The model then follows it with `job_output`, answers prompts with `job_input`, and stops it with
`job_kill`. `job_output` with `wait_for` blocks until a regex appears, which saves polling.

When tmux is installed, each job runs in its own tmux session on a private tmux server
(`tmux -L gomcp`), so a person can watch or take over:

```sh
tmux -L gomcp ls                         # as the service user
tmux -L gomcp attach -t '=gomcp-3'       # job 3 (= is an exact match, quoted for zsh); detach with Ctrl-b d
```

Without tmux, or with `--job-backend pipe`, jobs run as plain processes with their output in a
file. They can still be read, killed and sent lines of input, but have no terminal and can't be
attached to. Job state and logs live in `<data-dir>/jobs`, so jobs outlive the MCP session that
started them. The 50 most recent finished jobs are kept. With the installed systemd units and auditing enabled,
restarting the MCP transport preserves the worker that owns the jobs, including pipe-job input.

A job runs for at most 7 days (`--job-timeout`). The `bash` call that starts it can set its own
limit in seconds with `timeout`, or ask for none with `timeout: -1`, for something that should
keep running after the agent's work is done. `--job-max-timeout` caps every job, including those
that ask for no limit. A job past its limit gets SIGTERM, then SIGKILL 10 seconds later, and
`job_output` and `job_list` say it was stopped at its time limit. `gomcp serve` checks for such
jobs every minute; jobs started by any gomcp process that shares the data directory are covered,
but nothing stops them while no `gomcp serve` is running.

#### Continue a foreground command at its timeout

Pass `{"command":"make","timeout":60,"background_on_timeout":true}` to wait up to a minute for
a build. If the build finishes in time, the call returns its output and exit code. If it is still
running at the deadline, the call returns a job ID and expiry. Use `job_output` or `wait_for` with
that ID to follow the original build. A `wait_for` timeout leaves the build running.

| Effective foreground timeout | Extra runtime from the foreground deadline |
| --- | --- |
| Under 8 hours | 1 day |
| 8 hours to under 24 hours | 3 days |
| 24 hours to under 72 hours | 7 days |
| 72 hours or more | No extension |

The server applies `--max-timeout` before choosing the tier. `--job-max-timeout` caps total time
from launch. If that cap leaves no extra time, the foreground timeout stops the command.
The extension is granted once. Explicit background jobs use their normal job timeout.

Eligible calls use a pipe job to record combined output from launch. While the foreground call waits,
`job_list` can show that record. An inline completion removes it. After handoff the job keeps its
original closed stdin, and session directory or environment changes stay local to the job.
Use `background: true` at launch for interactive jobs. A client cancellation before handoff stops
the foreground execution. Set `--background-on-timeout` to enable handoff by default on a server.
A call can set `background_on_timeout: false` to request a hard stop. Handoff requires
`job_output`. A session shell acknowledges that it has restored its variables before the
caller receives the job ID, so the session can be closed immediately afterward.

#### Background searches, waits and host queries

Pass `{"pattern":"build failed","path":".","background":true}` directly to `search_text`.
It returns a job ID. Read the matching lines and summary with `job_output`. A failed search
records its diagnostic and a nonzero exit code. `wait_for` with the job ID waits for completion,
and `job_kill` stops a running search.

The same arguments work on `find_files`, `read_file`, `file_info`, `list_directory`, `wait_for`,
`journal`, `service_status`, `network_info`, `list_processes` and `list_packages`. These jobs run
the native tool with its usual arguments, session directory and access checks. Results become
available when the tool finishes. Background execution requires the server's job tools.

Use `background_on_timeout: true` and a foreground `timeout` in seconds to wait for a result
inline and hand off slow work using the same extension tiers as Bash. For `wait_for`, the
foreground limit defaults to `--wait-timeout` and the extended wait also respects
`--wait-max-timeout`. An immediate background wait keeps its normal condition timeout.
A background pattern wait sets its starting position before returning the job ID, so it can
observe a matching line written immediately after the reply.
Tools that call an external helper also retain that helper's own time limit.

### Recovering after an MCP server restart

With the default audit database, ordinary foreground shell commands, file or journal waits and
other tool calls run in an execution process. The original call owns its timeout, file position,
session lock and audit ID. If the MCP transport dies, that call can finish while the client is
disconnected. Closing the MCP client's stdio connection also leaves an accepted call running.
An explicit MCP cancellation still stops the call.

1. Reconnect to the same host, data directory and audit database. Call `guest_health` to see
   open sessions, live calls, the number of processes executing them, and running background jobs.
   Health checks exclude themselves. Calls and jobs whose activity cannot be verified have separate counts.
2. In stateful mode, use `session_list` to find the existing workspace and pass its ID again.
3. Use `audit_log` with `tool` or `in_session` to find the original call. Query its numeric
   `id` for the outcome and retained output. Use `job_list` and `job_output` for background jobs.

The old JSON-RPC connection ends on restart. Reconnecting and reading the receipt never
resubmits a command. If the execution process also dies, the unfinished receipt remains and
the call is never replayed, including after a host reboot. Existing audit retention, output
limits and read-only redaction apply. `--audit-db off` opts out of call recording and recovery.

The installer gives `gomcp-calls.service` a private socket and a separate systemd control
group. Restarting `gomcp.service` leaves accepted calls and pipe input available to its
replacement. Automatic selection requires the stock installed units. With custom unit files
or drop-ins, the transport uses a child in its own control group, preserving its OS restrictions.
A full restart of that group also ends its children. To use the separate service with custom units,
apply the same OS policy and credentials to the worker and explicitly set `GOMCP_CALL_SOCKET` to
`/run/gomcp-calls/worker.sock` in both service units. Both services must use matching tool and audit settings. After a policy
change or binary upgrade, let active calls finish before restarting the execution service to
apply it. Stopping the execution service ends its work. A standalone or stdio server uses a
private child process instead. A replacement can read that child's results and job output;
pipe input remains with the original execution process. Tmux jobs keep their own terminal.

### wait_for

`wait_for` waits for exactly one condition, checking about every half second until it holds or the
timeout runs out (default 60 s, at most 2 h: it is for an agent's next step; follow longer work as a
background job):

| Argument | Waits until |
| --- | --- |
| `service` (+ `state`) | a systemd unit is `active`, or another state |
| `port` (+ `closed`) | a TCP port accepts connections (or stops). A bare port or `:port` means 127.0.0.1 |
| `url` (+ `status`, `contains`, `insecure`) | a URL returns 2xx, or that status, and optionally contains text |
| `file` (+ `pattern`, `existing`) | a file exists, or a new line matching a regex is written to it |
| `journal` + `pattern` | a new journal line for a unit matches a regex |
| `job` (+ `pattern`, `existing`) | a background job ends, or a line in its output matches a regex |

With `job` and `pattern`, use `existing: true` to search from the beginning of the job log,
including output returned at launch. By default the wait watches lines starting after the call
begins. It searches displayed text and leaves the `job_output` read position alone. An unterminated
prompt is checked as its line grows, when the log stays quiet for a poll, and when the job ends.
Lines over 8 MiB are skipped. The wait returns an error if the job ends before a match. Searching job output requires `job_output` to be enabled.

On timeout it fails with the last thing it saw, for example `last seen: status 503 Service Unavailable`.
A failed connection or request is reported by its kind (`connection refused`, `timed out`,
`not a valid HTTP response`, ...), never with text the other side sent: a redirect to a
destination that is not allowed does not name it.

What `port` and `url` may reach is set by `--wait-mode` (`GOMCP_WAIT_MODE`):

| Mode | Reaches |
| --- | --- |
| `local` (default) | this host only: loopback, and the addresses of its interfaces that are up |
| `allow` | `local`, plus what `--wait-targets` (`GOMCP_WAIT_TARGETS`) lists |
| `block` | any destination, except the ones `--wait-targets` lists (they win, even over this host's own addresses) |
| `open` | any destination |

`local` is the default because `wait_for` is read-only, stays on with `--read-only` and may be run
by clients without asking, so on its own it must not reach cloud metadata, other machines'
internal services or outside hosts. Services on this host itself stay reachable, also with
`--read-only`. A virtual IP bound to an interface of this host that is up (a load balancer's, or
a Kubernetes Service's under a proxy that brings its interface up) counts as this host, even
when the kernel forwards it elsewhere. kube-proxy's IPVS mode keeps its Service addresses on
`kube-ipvs0`, which is down, so those do not count.

The field's former name, `--wait-hosts` (`GOMCP_WAIT_HOSTS`), still works, with a warning that it
deprecated. On its own it also selects `allow`, since under the new default it would otherwise be
read and ignored: a server configured only through the old name keeps reaching its hosts. A mode
given on the command line stays authoritative.

`--wait-targets` is where those destinations are listed: IP addresses, CIDRs, host names or `*`
(what each mode makes of them is below). A flag given on the command line outranks its variable
even when it is empty, so `--wait-targets=` clears an inherited list. A server that watches a few known hosts, or one that
must not reach a few, then says so once instead of on every call. For example:

```sh
gomcp serve --wait-mode allow --wait-targets 192.0.2.0/24,db.example.com
gomcp serve --wait-mode block --wait-targets 169.254.169.254,fd00:ec2::254
```

An unusable target fails at startup rather than on the first wait: an entry that is not of those
kinds, or an address with an IPv6 zone. Targets set while the mode is `local` are read but not
used, and the server warns about them at startup, so setting rules without the mode cannot
silently leave waits failing. In `open` the targets are unused too and are not checked.

In `block`, an entry must be an address or a CIDR: a host name cannot be a rule, because it
resolves to addresses and only those are compared, so the name would refuse nothing. `*` is
refused in `block` too, since it would leave not even this host reachable; use `local`. A
destination that is a name is allowed in `block` only if *every* address it resolves to is, so a
name that resolves to the cloud metadata address and to an ordinary one is refused: the metadata
address would otherwise answer. For the same reason the refusal does not name which address was
refused.

In `local`, the rules are parsed but do not apply, `*` included: the reach stays this host only.
A mode is stored in its lower-case form wherever it is read, so `LOCAL` and `local` are the same
policy to the network check, to the open-world hint and to the execution service, which compares
a fingerprint of the configuration.

In `allow`, a host name allows only a name written the same, apart from the case of ASCII letters:
`db.example.com` does not allow `db.example.com.`, which DNS looks up as another name (without
the search domains), and a name with other than ASCII characters never matches (a `url` looks
such a name up by its ASCII IDNA form, and that form must match). An entry whose last label is
all digits, such as `192.168.1.300` or `10.1`, is refused at startup as a mistyped IP address.

The check is made on the address actually connected to, after the DNS lookup and on every
redirect, so a name that resolves elsewhere or a redirect does not get around it. No proxy from
the environment is used. A name is still looked up in DNS before its address is checked, and
that lookup reaches the name's DNS servers even when the connection is then refused, so the
name itself can carry data out. `wait_for` is marked `openWorldHint` in every mode that can reach
further than this host, and a refused destination's error says what to change.

An IPv6 address with a zone, such as `[fe80::1%eth0]:22`, is this host only if the interface the
zone names (`eth0`, or an index such as `2`) is up and has that address: the same link-local
address can be this host on one interface and another machine on the next. An address or CIDR
in `--wait-targets` matches a destination whatever its zone, so `fe80::1` refuses (in `block`) or
allows (in `allow`) `fe80::1` on every interface. An entry cannot have a zone itself:
`fe80::1%eth0` is refused at startup rather than allowed or refused on every interface.

### Audit log

Every tool call goes to an audit database as well as to the log. Each record holds the time,
duration, host, tool, arguments, result (output capped at 64 kB), error, client name and version,
MCP session, transport and remote address, and in [stateful mode](#stateful-mode-sessions) the
session the call was made in. Use it to review what an agent did on a machine, or
let the model review it with the `audit_log` tool. Results are newest first, up to `limit`
per page (default 50, maximum 1000). If older matches exist, the footer gives a `before_id`:
repeat the same filters with that value to continue below the last displayed ID. Newer calls
can arrive between requests without moving the cursor. Each page applies `since` relative to the
time of that request. A call can age out of the window or finish between pages. If one row exceeds the
output budget, the page gives its `id` for lookup and the next `before_id` if available.

When MCP rejects a decoded `tools/call` request before dispatch because the tool name is
unknown or the tool arguments are invalid, gomcp logs a warning and records a failed call
with zero execution time. The record includes the requested tool, client information and,
in stateful mode, a valid ID in a single top-level `session` argument.
The reason is either `unknown tool` or `invalid tool arguments`. The arguments and the SDK's
validation message are omitted because they can contain sensitive values. If the insert fails,
gomcp logs the storage error and preserves the MCP response. Rejections arriving after shutdown
has closed the audit writer are logged as warnings.

A call is recorded when it starts, before the tool runs, and completed when it ends. A call without
a result shows as `RUNNING` while the gomcp process that runs it is alive, and as `INTERRUPTED` once
that process is gone (killed, crashed or restarted during the call). Where gomcp cannot tell which, it
shows `UNFINISHED`: for another host's calls, and when the process id is in use but gomcp cannot tell
since when, so it may be a later process. That can happen for a process the system does not show in full, for example another user's process on Windows, or one that
`/proc` hides on Linux (mounted with a `hidepid` option, or `ProtectProc=` in a systemd unit).
Failed-call searches include all three.

The recorded arguments are the ones the tool ran with: the client's JSON decoded and encoded again,
so the spacing, key order and `\u` escapes the client sent cannot hide a command from the record or a
search. A call whose arguments give a key twice is refused. Arguments over 256 kB keep only their
first and last 128 kB, and the log line only 256 bytes of each end: padding inside a value (spaces,
or control characters, which take 6 bytes each once encoded) can push a command into the part that
is not kept.
`audit_log` and `gomcp audit` print control characters (escape sequences, carriage returns, tabs,
bidi overrides) as escapes such as `\x1b`, so a stored value cannot fake rows or fields, or write to
your terminal.

Recording fails open: if the database cannot be written, the call still runs, and the log gets an
error with the tool and its arguments (errors show at every `--log-level`). With `--audit-required`,
every call but `audit_log` whose start cannot be recorded is refused instead; `audit_log`, which only
reads the log, is recorded when it ends and runs even when that fails. A call cancelled while its
start is being recorded (gomcp is stopping, or the client went away) does not run either, and is
recorded as not run. If optional auditing fails at startup, the worker tries to record the whole
call when it finishes. A database outage lasting through both writes can leave that call without
an audit receipt. Once the start has been recorded, a result that cannot be stored when the call
ends is kept in memory, up to 1000 results per execution process. A disconnected worker stays
alive to retry those writes. When the worker itself shuts down, it makes a final attempt of up to
3 seconds. Until it is stored, the gomcp process that ran the call
shows its result, and other gomcp processes show the call without one (`RUNNING`, or `UNFINISHED`
where that cannot be told). A result that is never stored (too many wait, or the database is still
down when gomcp stops) gets an error in the log, and its call stays without a result, as if gomcp
had stopped during it: `RUNNING` or `UNFINISHED` while that gomcp process runs, and `INTERRUPTED`
once it has stopped.

In a PostgreSQL database shared by several hosts, `audit_log` shows only the calls on its own host;
`--audit-log-all-hosts` lets it show every host's. A SQLite file holds only its machine's calls, also
those recorded under an earlier hostname, and `audit_log` shows them all. `gomcp audit` shows every
host's calls, and `--host` picks one.

`audit_log` shows the arguments and output of every client's calls on the host, not only its own
client's: gomcp servers that share a data directory (an HTTP service and the SSH sessions of the same
user) see each other's calls. A server without `bash` (`--read-only`) withholds the output and errors
of every call, which may hold sudo output, and the arguments of `bash`, `job_input`, `job_kill`,
`write_file`, `edit_file`, `wait_for` and `audit_log`, which may hold commands, text typed into a job,
file contents, a password in a `wait_for` URL or the text another client searched the log for. The
arguments of the other tools (paths, patterns, unit names) show. Its `audit_log` cannot search for
text either. gomcp's own state holds the same, so its file tools keep out of it: `read_file`,
`file_info`, `list_directory`, `find_files`, `search_text` and `wait_for` (and `write_file` and
`edit_file` with `--disable bash`) refuse paths in its data directory, where background jobs keep
their commands and terminal output, and its SQLite audit database with the `-wal`, `-shm` and
`-journal` files, also by another name: through a symlink, a Windows junction or a bind mount, or a
hard link to the database. A symlink can change between the check of a path and the open, so on
Linux, macOS and Windows they check each file and directory they open as well, before they read or
write it, and `write_file` makes a missing directory only in one it checked (elsewhere, and on Linux
without a readable `/proc`, they check only whether it is the data directory, its `jobs` directory or a
database file itself). They also refuse the paths that open a file by its number, which name no file
to compare: `/dev/fd/N`, `/proc/<pid>/fd/N` and macOS's `/.vol`. Searches and listings of the directories above leave them
out: the data directory and its `jobs` directory also under another name (a bind mount), the database
files under their own names only, though `search_text` does not read a hard link to one either.
`find_files` and `search_text` open each directory and file from the directory above it, which they
checked, and follow no link out of the directory they search. On Windows, a directory or file that a
file system filter shows from elsewhere (the parts of AppData that a packaged app sees in its own
folder) cannot be opened that way: they and `write_file` open it by its path instead, after the link
check, so a link that takes its place in between is followed there (and what it leads to is checked
once open). `wait_for` with `job`
still reads the job records there: it tells whether a job of the data directory has ended, its exit
code and whether it hit its time limit. `--audit-log-details` shows all of it, and lets the file tools in.

This keeps the withheld text from the clients only while gomcp's state is private to the servers
with `bash`. A server without `bash` knows only its own data directory and audit database: those of
another gomcp run as the same user are open to its file tools. Either let it share them with the
full-access server, as servers of one user do by default, or, simplest, give each server a separate
`--data-dir` and run the one without `bash` as a user of its own. Its `audit_log` then holds only its
own clients' calls, and the other data directory (mode 0700) is closed to it. The log holds some of
it too: at `--log-level info` each call's line has up to 512 bytes of its arguments, and a failed
call's up to 1 KiB of its error. Under systemd that goes to the journal, which a server without
`bash` reads with `journal` and `wait_for` when it may (`--sudo`, or a user in the `adm` or
`systemd-journal` group). So does the process table: `list_processes` shows every process's command
line, as `ps` does, that of a running `bash` call or background job (`bash -lc <command>`) too, and
the tmux server that runs the jobs keeps the command of the job that started it in its own;
`service_status` shows those of a unit's processes. A server without `bash` run as a user of its own
sees only that user's processes in `list_processes` when `/proc` hides the others from it
(`ProtectProc=invisible` in its systemd unit, or `/proc` mounted with `hidepid=invisible`). That
does not cover `service_status`, which gets a unit's processes from systemd: to keep both out, run
that server with `--disable list_processes,service_status`.

SQLite is the default and needs no setup: the database is `<data-dir>/audit.db`, mode 0600.
The data directory defaults to `~/.local/state/gomcp` for the user gomcp runs as. To keep records
from many hosts in one place, point every host at PostgreSQL:

```sh
gomcp serve --audit-db postgres --audit-dsn-file /etc/gomcp/audit-dsn
# the file holds e.g. postgres://gomcp:secret@db.example.net:5432/gomcp?sslmode=verify-full
```

The schema is created and migrated on start (with [goose](https://github.com/pressly/goose)).
`--audit-retention 90d` keeps results for 90 days after completion and preserves outstanding calls.
Unfinished receipts, including interrupted calls, stay available for inspection. Results recorded by
older binaries use the original estimate of start time plus tool runtime. Each PostgreSQL host prunes
its own completed records. `--audit-db off` turns the log off.
Search it from a shell, as the same user and with the same `--audit-*` settings:

```sh
gomcp audit                              # the last 24 hours, newest first
gomcp audit --tool bash --since 7d --grep apt
gomcp audit --failed                     # failed calls, and calls that never finished
gomcp audit --host web01                 # one host's calls in a shared database
gomcp audit --session s1a2b3c4d5e6f      # the calls of one session (stateful mode)
gomcp audit --id 42                      # one call in full, with its output
```

#### One PostgreSQL database for several hosts

With one PostgreSQL credential shared by every host, any host can rewrite, delete or forge every
host's records, or drop the table and stop recording everywhere: an agent with `bash` can read the
credential its gomcp uses. Give each host a role of its own with only the rights gomcp needs, and
leave schema changes to an owner role. As a superuser:

```sql
CREATE ROLE gomcp_owner LOGIN PASSWORD '...';
CREATE DATABASE gomcp OWNER gomcp_owner;
REVOKE CONNECT ON DATABASE gomcp FROM PUBLIC;
-- before PostgreSQL 15, in the gomcp database (where public belongs to the superuser):
--   REVOKE CREATE ON SCHEMA public FROM PUBLIC; ALTER SCHEMA public OWNER TO gomcp_owner;
```

Create the schema with the owner's DSN, and again after each gomcp upgrade:

```sh
gomcp audit migrate --audit-db postgres --audit-dsn-file owner-dsn
```

`gomcp audit migrate` always migrates, and refuses `--audit-migrate=false` (or a false
`GOMCP_AUDIT_MIGRATE`); `gomcp audit --audit-migrate=false` checks the schema without changing it,
as the hosts below do.

Then, for each host, again as a superuser in the gomcp database:

```sql
CREATE ROLE gomcp_web01 LOGIN PASSWORD '...';
GRANT CONNECT ON DATABASE gomcp TO gomcp_web01;
GRANT SELECT ON goose_db_version TO gomcp_web01;      -- check the schema version
GRANT INSERT, SELECT ON tool_calls TO gomcp_web01;    -- record calls, read them
GRANT UPDATE (duration_ms, ok, error, output, output_bytes, finished, finished_at) ON tool_calls TO gomcp_web01;
GRANT USAGE ON SEQUENCE tool_calls_id_seq TO gomcp_web01;
```

When upgrading an existing host role to schema version 4, grant `UPDATE (finished_at)` on
`tool_calls` to that role after migration. Run each host with its own DSN and
`--audit-migrate=false`, so it never needs to change the schema.
What these rights allow:

- `INSERT` adds records, also ones that name another host, unless row-level security ties each role
  to its host (below).
- `SELECT` is needed to record (gomcp reads back the new record's id, and finds it again to complete
  it); it also lets the role read every host's records, arguments and output.
- `UPDATE` on the result columns completes a call's record when the call ends. It lets the role change
  the output, error, success and completion time of a recorded result. The tool, arguments, host and
  start time stay fixed. Without row-level security that holds for every host's records.
- `DELETE` is needed only for `--audit-retention` on the host, and lets the role delete records (every
  host's, without row-level security). The database owner can use the following query to prune
  completed results across hosts.

  ```sql
  DELETE FROM tool_calls
  WHERE finished
    AND COALESCE(finished_at, started_at + duration_ms * interval '1 millisecond')
          < now() - interval '90 days';
  ```

- The role owns nothing, so it cannot alter or drop the tables.

Row-level security can also limit each role to its own host's records, by the host name gomcp
records (what `hostname` prints). The owner and superusers are not limited: use them for
`gomcp audit` across hosts, for migrations and for pruning. As a superuser:

```sql
CREATE TABLE gomcp_hosts (db_role name PRIMARY KEY, host text NOT NULL);
INSERT INTO gomcp_hosts VALUES ('gomcp_web01', 'web01');
GRANT SELECT ON gomcp_hosts TO gomcp_web01;
ALTER TABLE tool_calls ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_host ON tool_calls
    USING (host = (SELECT host FROM gomcp_hosts WHERE db_role = current_user))
    WITH CHECK (host = (SELECT host FROM gomcp_hosts WHERE db_role = current_user));
```

## Install

Download the archive for your platform from the
[releases](https://github.com/seanmmitchell/gomcp/releases), or build from source with Go 1.25+:

```sh
go install github.com/seanmmitchell/gomcp/cmd/gomcp@latest
# or, in a checkout:
make build            # bin/gomcp
make dist             # release archives for every platform into dist/
```

Release binaries are built for Linux (amd64, arm64, armv7, 386), macOS (amd64, arm64),
FreeBSD (amd64) and Windows (amd64, arm64). The full tool set targets Linux. On other systems
the shell and file tools work, and the Linux-specific views either fall back to what is
available or return an error.

## Use it from Claude Code over SSH (stdio)

With stdio, there is no network port and no token. SSH key authentication is the access control.
Copy the binary to the machine, then register it:

```sh
scp gomcp my-vm:/usr/local/bin/gomcp          # or ~/bin/gomcp
claude mcp add my-vm -- ssh -T -o BatchMode=yes my-vm /usr/local/bin/gomcp
```

## Serve HTTP for Open WebUI and other network clients

The HTTP mode serves [streamable HTTP](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http)
at `http://<address>/mcp`. Each request to `/mcp` requires a bearer token.
The HTTP transport is stateless in both gomcp session modes.
`/healthz` answers `ok` without a token. While the transport is running, closing the HTTP request cancels its tool call. If the transport
itself restarts, the execution process can still finish and record the result.

On a systemd machine, the installer in each release archive sets everything up. It creates a token,
writes the settings, installs the unit, and can add an nftables rule that only lets your clients in:

```sh
tar xzf gomcp_v0.1.0_linux_amd64.tar.gz && cd gomcp_v0.1.0_linux_amd64
sudo ./deploy/install.sh --user localadmin --listen 192.0.2.10:8765 --allow 192.0.2.20
sudo cat /etc/gomcp/token
```

On a shared host, set `GOMCP_MODE=stateful` in `/etc/gomcp/gomcp.env`. If the service account
has no writable home, set `GOMCP_WORKSPACE_DIR=/var/lib/gomcp/workspaces` for shell sessions.
The stock units create `/var/lib/gomcp` for the service account. On a fresh installation with
no writable home or configured data directory, also set `GOMCP_DATA_DIR=/var/lib/gomcp`.
On an existing installation, keep its data directory so its jobs and audit history stay available.
Let active calls and jobs finish, then run `sudo systemctl restart gomcp-calls.service gomcp.service`
with the stock units.
Reconnect and call `session_start` once per independent task. With `bash` enabled, use the returned
workspace for that task's files. Jobs and host services are shared across sessions. When job tools are enabled,
`job_list` shows the session that started each job (`-` for a job started without a session).
Use `audit_log` with `in_session` to find one session's calls when auditing is enabled.

Running it again upgrades the binary and unit. It keeps the token, `/etc/gomcp/gomcp.env` (unless
`--force`) and the firewall. It warns when a group or others could read the kept token, or its
group is not root, as earlier installs on systemd before 247 let the service user's group read it:
whoever read it can still use it, so remove `/etc/gomcp/token`, run the installer again and give
the clients the new token. A firewall written by the installer moves to the port `gomcp.env`
listens on; a hand-written `/etc/gomcp/gomcp.nft` is kept as is. `--allow` replaces the allow-list
and `--no-firewall` removes the firewall.

To change the service account, let active calls and background jobs finish, then run
`sudo systemctl stop gomcp.service gomcp-calls.socket gomcp-calls.service` before reinstalling
with `--user`. The installer checks the live socket and worker owners before writing any files.

When you upgrade, check the kept `gomcp.env`: `GOMCP_READ_ONLY`, `GOMCP_AUDIT_REQUIRED` and
`GOMCP_AUDIT_MIGRATE` must be `true` or `false` (or `1`/`0`, `yes`/`no`, `on`/`off`) with no
comment after the value on the same line (systemd keeps it as part of the value). Older versions
quietly read another value as the variable's default; gomcp now refuses to start, and the installer
stops with "gomcp did not start" and the error. Fix the line and run `systemctl restart gomcp`.
The other booleans (`GOMCP_SUDO`, `GOMCP_AUDIT_LOG_*`) still read another value as false, now with
a warning in the log.

To do it by hand or try it out:

```sh
gomcp token > ~/.gomcp-token && chmod 600 ~/.gomcp-token
gomcp serve --http 192.0.2.10:8765 --token-file ~/.gomcp-token --allowed-hosts 192.0.2.10,mcp-host
```

Clients send `Authorization: Bearer <token>`. In Open WebUI, add an MCP (streamable HTTP)
tool server with the URL `http://192.0.2.10:8765/mcp` and bearer authentication using the token.

See [deploy/](deploy) for the systemd unit, its environment file and the firewall
template. The unit has no sandboxing on purpose: the tools exist to administer the
machine. It passes the root-only token file to the service through `LoadCredential`
(systemd 247 or later; on older systemd `install.sh` makes the service user the token's
owner instead, mode 0400, never readable by a group). `/etc/gomcp/gomcp.env` is root-only
(0600) too, since systemd reads it as root; every run of the installer sets both files'
owner and mode again. With a firewall, the installer also adds a drop-in to
`nftables.service`, so reloading the system firewall does not drop gomcp's table.

## Configuration

Every flag has a matching `GOMCP_*` environment variable. A flag beats its variable.
A boolean variable takes `true` or `false` (or `1`/`0`, `yes`/`no`, `on`/`off`). Another value
(a comment after it too) is an error at startup for the variables that turn on a protection
(`GOMCP_READ_ONLY`, `GOMCP_AUDIT_REQUIRED`, `GOMCP_AUDIT_MIGRATE`), like a bad duration; for the
others, which grant more, gomcp reads it as false and logs a warning. A flag given on the command
line replaces its variable, and the error or warning with it.
`gomcp serve -h` prints the full list. For the token and the audit DSN, a value
(`GOMCP_TOKEN`) beats a file (`GOMCP_TOKEN_FILE`) when both come from the environment;
with neither, gomcp reads the `token` and `audit-dsn` credentials systemd passes in
`$CREDENTIALS_DIRECTORY`. Prefer the files: a secret set in `gomcp.env` is only as private
as that file (keep it 0600 root:root).

| Flag | Variable | Default | |
| --- | --- | --- | --- |
| `--http` | `GOMCP_HTTP` | (stdio) | serve HTTP on this address |
| `--token-file` / `--token` | `GOMCP_TOKEN_FILE` / `GOMCP_TOKEN` | | bearer token (required with `--http`) |
| `--allowed-hosts` | `GOMCP_ALLOWED_HOSTS` | any | Host header names to accept (DNS rebinding guard); a port is ignored |
| `--tls-cert`, `--tls-key` | `GOMCP_TLS_CERT`, `GOMCP_TLS_KEY` | | serve HTTPS |
| `--read-only` | `GOMCP_READ_ONLY` | false | turn off `bash` (and the job tools), `write_file`, `edit_file` |
| `--disable` | `GOMCP_DISABLE` | | comma-separated tools to turn off |
| `--wait-mode` | `GOMCP_WAIT_MODE` | `local` | what [`wait_for`](#wait_for) `port` and `url` may reach: `local`, `allow`, `block` or `open` |
| `--wait-targets` | `GOMCP_WAIT_TARGETS` | none | comma-separated destinations `wait_for` `port` and `url` reach (`allow`) or do not (`block`): IPs, CIDRs, host names, or `*` in `allow` only |
| `--sudo` | `GOMCP_SUDO` | false | run `journalctl`, `systemctl` and `ss` through `sudo -n` for a full view (under `timeout` when sudo also runs that without a password, so a stopped helper ends with what it started; with a NOPASSWD rule for just the helpers, add `/usr/bin/timeout` to it. Before sudo 1.9.15 gomcp finds out by trying it once per process, and sudo logs a try that needs a password as a failed sudo) |
| `--shell` | `GOMCP_SHELL` | `bash -lc` | the command `bash` runs commands with |
| `--timeout`, `--max-timeout` | `GOMCP_TIMEOUT`, `GOMCP_MAX_TIMEOUT` | 15m, 24h | default and longest timeout of a `bash` call |
| `--background-on-timeout` | `GOMCP_BACKGROUND_ON_TIMEOUT` | false | continue eligible foreground Bash and native tool calls as jobs when the foreground timeout expires |
| `--wait-timeout`, `--wait-max-timeout` | `GOMCP_WAIT_TIMEOUT`, `GOMCP_WAIT_MAX_TIMEOUT` | 1m, 2h | default and longest `wait_for` timeout |
| `--job-timeout` | `GOMCP_JOB_TIMEOUT` | 7d | time limit of a background job that sets none; `none` for no limit |
| `--job-max-timeout` | `GOMCP_JOB_MAX_TIMEOUT` | none | longest limit a job may ask for; `none` lets a job run with no limit (`timeout: -1`) |
| `--mode` | `GOMCP_MODE` | stateless | `stateful`: agents open [sessions](#stateful-mode-sessions), which keep a workspace, the working directory and exported variables |
| `--workspace-dir` | `GOMCP_WORKSPACE_DIR` | `~/gomcp-workspaces` | stateful mode: where each session's workspace is created, `<dir>/<id>`; required without a home directory |
| `--session-idle` | `GOMCP_SESSION_IDLE` | 7d | stateful mode: close a session unused this long (deleting the variables it kept), and forget one closed this long ago; `none` for never. A session keeps the limit of the server that started it |
| `--max-output` | `GOMCP_MAX_OUTPUT` | 100000 | bytes of text per tool result |
| `--name` | `GOMCP_NAME` | gomcp | server name reported to clients |
| `--instructions-extra` | `GOMCP_INSTRUCTIONS_EXTRA` | | site notes added to the host description, e.g. neighbouring services |
| `--instructions`, `--instructions-file` | `GOMCP_INSTRUCTIONS`, `GOMCP_INSTRUCTIONS_FILE` | generated | replace the host description entirely |
| `--log-level` | `GOMCP_LOG_LEVEL` | info | logs go to stderr, one line per tool call |
| `--data-dir` | `GOMCP_DATA_DIR` | `~/.local/state/gomcp` | background jobs and the SQLite audit database |
| `--job-backend` | `GOMCP_JOB_BACKEND` | auto | `tmux`, `pipe`, or `auto` (tmux when installed) |
| `--tmux-socket` | `GOMCP_TMUX_SOCKET` | gomcp | the tmux server (`tmux -L`) jobs run on |
| `--audit-db` | `GOMCP_AUDIT_DB` | sqlite | `sqlite`, `postgres` or `off` |
| `--audit-dsn-file` / `--audit-dsn` | `GOMCP_AUDIT_DSN_FILE` / `GOMCP_AUDIT_DSN` | `<data-dir>/audit.db` | SQLite file or PostgreSQL URL |
| `--audit-retention` | `GOMCP_AUDIT_RETENTION` | keep all | delete completed results older than this, e.g. `90d` (in a shared PostgreSQL database, only this host's) |
| `--audit-output` | `GOMCP_AUDIT_OUTPUT` | 65536 | bytes of each call's output to store; 0 stores none |
| `--audit-required` | `GOMCP_AUDIT_REQUIRED` | false | refuse every tool call but `audit_log` whose start cannot be recorded, instead of running it unrecorded |
| `--audit-log-all-hosts` | `GOMCP_AUDIT_LOG_ALL_HOSTS` | false | let `audit_log` show every host's calls in a shared database, not only this host's |
| `--audit-log-details` | `GOMCP_AUDIT_LOG_DETAILS` | false | let `audit_log` show output, errors and arguments on a server without `bash` (`--read-only`), which withholds them, and its file tools open the data directory (with the variables sessions exported) and audit database; in stateful mode `session_list` then shows sessions' directories and variable names |
| `--audit-migrate` | `GOMCP_AUDIT_MIGRATE` | true | create and upgrade the audit schema on start; `false` only checks it, and creates no table (a role without DDL rights) |

`--read-only`, or disabling `bash`, also turns off the job tools.

The data directory must be private. gomcp creates it and its `jobs` directory mode 0700 when
the SQLite audit database or the job tools use them, and refuses to start if either is a
symlink, belongs to another user or can be written by group or others, or if `audit.db` is a
symlink, another user's or open to group or others. The directories above it, up to your home
directory, must belong to you or root and not be writable by others, unless they have the
sticky bit like `/tmp` (group-writable is fine only when the group is your own private group,
which gomcp cannot check, and on Linux only without an ACL). Symlinks on the way, in the path or
in what they point to, must belong to you or root, and the directories that hold them, or that a
`..` in what they point to goes back up from, must pass the same checks, as must the directories
above them. These owner and mode
checks are Unix-only; the error says what to fix. `serve` needs a data directory even with
both off, since `wait_for` reads job records there: with no home directory (no
`$XDG_STATE_HOME`, `$HOME` or entry in the user database), or with an empty `--data-dir`,
gomcp asks for `--data-dir` instead of falling back to a shared directory such as `/tmp`.
In stateful mode the same checks apply to `<data-dir>/sessions` and, on a server with `bash`, to
the workspace directory: another user who could write to it could swap a session's workspace for one
of their own.

Other commands:

```sh
gomcp audit [--tool t] [--host h] [--session s] [--since 24h] [--grep x] [--failed] [--id n]   # search the audit log
gomcp audit migrate                         # create or upgrade the audit schema (as its owner)
gomcp tools [--read-only] [--disable x,y]   # which tools a configuration serves
gomcp token                                 # a random 256-bit token
gomcp version
```

## Development

```sh
make test     # go test -race ./...
make lint     # gofmt, go mod tidy, go vet
make help
```

Pull requests target `dev`, the default branch, and are squash-merged; `main` only
receives release merges from `dev`, and every release is a `v*` tag on `main`.
CI runs the tests on Linux, macOS and Windows, plus govulncheck, shellcheck and
a cross-build of every release platform, and must pass before a merge.
[docs/releasing.md](docs/releasing.md) covers the branch rules and how to cut a release;
the [release workflow](.github/workflows/release.yml) publishes the archives and `SHA256SUMS`.

## License

[MIT](LICENSE)
