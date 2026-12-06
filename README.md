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
| `guest_health` | One-call health check: OS, kernel, uptime, load, memory, swap, disk, failed units, NTP sync, sudo access. Includes warnings | no |
| `bash` | Run a command with `bash -lc`. Returns combined output and the exit code. The whole process group is killed on timeout (default 15 min, max 24 h). With `background: true` it starts a [background job](#background-jobs) instead | **yes** |
| `job_output` | New output of a background job since the last read, or from an offset. Can wait for a regex, or show the visible screen | no |
| `job_input` | Type a line, or send keys such as `C-c`, `Up` or `Enter`, to a running job, then return what it printed | **yes** |
| `job_kill` | Signal a job's process group (TERM by default) and optionally remove the job | **yes** |
| `job_list` | Background jobs with state, exit code, age, time limit and command | no |
| `wait_for` | Wait, with a timeout, until a service is active, a port opens or closes, a URL returns 200 (or a given status or text), a line appears in a file or the journal, or a job ends | no |
| `read_file` | Read a text file by line range. Refuses binary files | no |
| `write_file` | Write or append to a file and create parent directories | **yes** |
| `edit_file` | Replace exact text, unique unless `replace_all`. Handles CRLF files. Returns a unified diff of the change; `dry_run` shows the diff without writing | **yes** |
| `list_directory` | Entries with mode, size, mtime and symlink targets | no |
| `file_info` | Type, size, mode, owner, mtime, link target, text/binary, line count | no |
| `find_files` | Find by name glob, type and depth, like `find` | no |
| `search_text` | Regex search through files, like `grep -rn`. Skips binary and large files | no |
| `list_processes` | `ps`, sorted by CPU, memory, PID or age, with a filter | no |
| `service_status` | One systemd unit in detail, or a list of running and failed services | no |
| `journal` | `journalctl` by unit, time window, priority and pattern. Falls back to syslog | no |
| `network_info` | Interfaces, routes, DNS, and listening sockets with owning processes | no |
| `list_packages` | Installed packages from dpkg, rpm, pacman, apk or Homebrew | no |
| `audit_log` | Search the [audit log](#audit-log) of past tool calls by tool, host, age, text or failure; show one call in full | no |

Every tool returns plain text, capped at 100 kB by default with the middle elided.
The read-only tools carry the MCP `readOnlyHint`, so clients can auto-approve them.
On connect, the server sends the model a short description of the host it is on:
OS, vCPUs, RAM, disk, user and sudo access.

Paths may use `~`. Relative paths resolve against the service user's home directory.
The tools run with that user's rights. For root-only files, the model uses `sudo` through `bash`.

### Background jobs

Builds, scans, servers and interactive programs don't fit in one tool call. `bash` with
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
started them. The 50 most recent finished jobs are kept. Under systemd, restarting or stopping
the unit ends its running jobs, because they belong to the unit's cgroup.

A job runs for at most 7 days (`--job-timeout`). The `bash` call that starts it can set its own
limit in seconds with `timeout`, or ask for none with `timeout: -1`, for something that should
keep running after the agent's work is done. `--job-max-timeout` caps every job, including those
that ask for no limit. A job past its limit gets SIGTERM, then SIGKILL 10 seconds later, and
`job_output` and `job_list` say it was stopped at its time limit. `gomcp serve` checks for such
jobs every minute; jobs started by any gomcp process that shares the data directory are covered,
but nothing stops them while no `gomcp serve` is running.

### wait_for

`wait_for` waits for exactly one condition, checking about every half second until it holds or the
timeout runs out (default 60 s, at most 2 h: it is for an agent's next step; follow longer work as a
background job):

| Argument | Waits until |
| --- | --- |
| `service` (+ `state`) | a systemd unit is `active`, or another state |
| `port` (+ `closed`) | a TCP port accepts connections (or stops). A bare port means 127.0.0.1 |
| `url` (+ `status`, `contains`, `insecure`) | a URL returns 2xx, or that status, and optionally contains text |
| `file` (+ `pattern`, `existing`) | a file exists, or a new line matching a regex is written to it |
| `journal` + `pattern` | a new journal line for a unit matches a regex |
| `job` | a background job ends |

On timeout it fails with the last thing it saw, for example `last seen: status 503`.

### Audit log

Every tool call goes to an audit database as well as to the log. Each record holds the time,
duration, host, tool, arguments, result (output capped at 64 kB), error, client name and version,
MCP session, transport and remote address. Use it to review what an agent did on a machine, or
let the model review it with the `audit_log` tool.

SQLite is the default and needs no setup: the database is `<data-dir>/audit.db`, mode 0600.
The data directory defaults to `~/.local/state/gomcp` for the user gomcp runs as. To keep records
from many hosts in one place, point every host at PostgreSQL:

```sh
gomcp serve --audit-db postgres --audit-dsn-file /etc/gomcp/audit-dsn
# the file holds e.g. postgres://gomcp:secret@db.example.net:5432/gomcp?sslmode=verify-full
```

The schema is created and migrated on start (with [goose](https://github.com/pressly/goose)).
`--audit-retention 90d` deletes older records, and `--audit-db off` turns the log off.
Search it from a shell, as the same user and with the same `--audit-*` settings:

```sh
gomcp audit                              # the last 24 hours, newest first
gomcp audit --tool bash --since 7d --grep apt
gomcp audit --failed
gomcp audit --id 42                      # one call in full, with its output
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
at `http://<address>/mcp`. It runs stateless and requires a bearer token on every request.
`/healthz` answers `ok` without a token.

On a systemd machine, the installer in each release archive sets everything up. It creates a token,
writes the settings, installs the unit, and can add an nftables rule that only lets your clients in:

```sh
tar xzf gomcp_v0.1.0_linux_amd64.tar.gz && cd gomcp_v0.1.0_linux_amd64
sudo ./deploy/install.sh --user localadmin --listen 192.0.2.10:8765 --allow 192.0.2.20
sudo cat /etc/gomcp/token
```

Running it again upgrades the binary and unit. It keeps the token, `/etc/gomcp/gomcp.env` (unless
`--force`) and the firewall. A firewall written by the installer moves to the port `gomcp.env`
listens on; a hand-written `/etc/gomcp/gomcp.nft` is kept as is. `--allow` replaces the allow-list
and `--no-firewall` removes the firewall.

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
(systemd 247 or later; on older systemd `install.sh` makes the token readable by the
service user's group instead). With a firewall, the installer also adds a drop-in to
`nftables.service`, so reloading the system firewall does not drop gomcp's table.

## Configuration

Every flag has a matching `GOMCP_*` environment variable. A flag beats its variable.
`gomcp serve -h` prints the full list. For the token and the audit DSN, a value
(`GOMCP_TOKEN`) beats a file (`GOMCP_TOKEN_FILE`) when both come from the environment;
with neither, gomcp reads the `token` and `audit-dsn` credentials systemd passes in
`$CREDENTIALS_DIRECTORY`.

| Flag | Variable | Default | |
| --- | --- | --- | --- |
| `--http` | `GOMCP_HTTP` | (stdio) | serve HTTP on this address |
| `--token-file` / `--token` | `GOMCP_TOKEN_FILE` / `GOMCP_TOKEN` | | bearer token (required with `--http`) |
| `--allowed-hosts` | `GOMCP_ALLOWED_HOSTS` | any | Host header names to accept (DNS rebinding guard); a port is ignored |
| `--tls-cert`, `--tls-key` | `GOMCP_TLS_CERT`, `GOMCP_TLS_KEY` | | serve HTTPS |
| `--read-only` | `GOMCP_READ_ONLY` | false | turn off `bash` (and the job tools), `write_file`, `edit_file` |
| `--disable` | `GOMCP_DISABLE` | | comma-separated tools to turn off |
| `--sudo` | `GOMCP_SUDO` | false | run `journalctl`, `systemctl` and `ss` through `sudo -n` for a full view |
| `--shell` | `GOMCP_SHELL` | `bash -lc` | the command `bash` runs commands with |
| `--timeout`, `--max-timeout` | `GOMCP_TIMEOUT`, `GOMCP_MAX_TIMEOUT` | 15m, 24h | default and longest timeout of a `bash` call |
| `--wait-timeout`, `--wait-max-timeout` | `GOMCP_WAIT_TIMEOUT`, `GOMCP_WAIT_MAX_TIMEOUT` | 1m, 2h | default and longest `wait_for` timeout |
| `--job-timeout` | `GOMCP_JOB_TIMEOUT` | 7d | time limit of a background job that sets none; `none` for no limit |
| `--job-max-timeout` | `GOMCP_JOB_MAX_TIMEOUT` | none | longest limit a job may ask for; `none` lets a job run with no limit (`timeout: -1`) |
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
| `--audit-retention` | `GOMCP_AUDIT_RETENTION` | keep all | delete records older than this, e.g. `90d` |
| `--audit-output` | `GOMCP_AUDIT_OUTPUT` | 65536 | bytes of each call's output to store; 0 stores none |

`--read-only`, or disabling `bash`, also turns off the job tools.

Other commands:

```sh
gomcp audit [--tool t] [--since 24h] [--grep x] [--failed] [--id n]   # search the audit log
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
