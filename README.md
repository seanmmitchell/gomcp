# gomcp

**gomcp** is a small [Model Context Protocol](https://modelcontextprotocol.io)
server in a single static Go binary. It gives a model a shell, file tools and
read-only views of the machine it runs on: health, processes, services, the
journal, the network and installed packages.

Copy one file to a VM, run it, and Claude Code (over SSH), Open WebUI or
any other MCP client can work on that machine. There is no Python, no virtualenv
and no runtime to install. It is built on the official
[MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk).

gomcp is MIT-licensed and kept in a private repository on
[GitHub](https://github.com/seanmmitchell/gomcp).

> **Warning.** gomcp hands whoever can reach it a shell running as the service
> user. Usually that user has sudo, so it amounts to root on the machine. Use it on machines and
> networks you control. Keep the HTTP port behind a firewall, guard the token like an SSH
> key, or run it with `--read-only`.

## Tools

| Tool | What it does | Changes the host |
| --- | --- | --- |
| `guest_health` | One-call health check: OS, kernel, uptime, load, memory, swap, disk, failed units, NTP sync, sudo access. Includes warnings | no |
| `bash` | Run a command with `bash -lc`. Returns combined output and the exit code. The whole process group is killed on timeout (default 5 min, max 1 h) | **yes** |
| `read_file` | Read a text file by line range. Refuses binary files | no |
| `write_file` | Write or append to a file and create parent directories | **yes** |
| `edit_file` | Replace exact text, unique unless `replace_all`. Handles CRLF files | **yes** |
| `list_directory` | Entries with mode, size, mtime and symlink targets | no |
| `file_info` | Type, size, mode, owner, mtime, link target, text/binary, line count | no |
| `find_files` | Find by name glob, type and depth, like `find` | no |
| `search_text` | Regex search through files, like `grep -rn`. Skips binary and large files | no |
| `list_processes` | `ps`, sorted by CPU, memory, PID or age, with a filter | no |
| `service_status` | One systemd unit in detail, or a list of running and failed services | no |
| `journal` | `journalctl` by unit, time window, priority and pattern. Falls back to syslog | no |
| `network_info` | Interfaces, routes, DNS, and listening sockets with owning processes | no |
| `list_packages` | Installed packages from dpkg, rpm, pacman, apk or Homebrew | no |

Every tool returns plain text, capped at 100 kB by default with the middle elided.
The read-only tools carry the MCP `readOnlyHint`, so clients can auto-approve them.
On connect, the server sends the model a short description of the host it is on:
OS, vCPUs, RAM, disk, user and sudo access.

Paths may use `~`. Relative paths resolve against the service user's home directory.
The tools run with that user's rights. For root-only files, the model uses `sudo` through `bash`.

## Install

Download the archive for your platform from the
[releases](https://github.com/seanmmitchell/gomcp/releases), or build from source with Go 1.25+:

```sh
# the repository is private: let Go fetch it with your git credentials
GOPRIVATE=github.com/seanmmitchell/* go install github.com/seanmmitchell/gomcp/cmd/gomcp@latest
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

To do it by hand or try it out:

```sh
gomcp token > ~/.gomcp-token && chmod 600 ~/.gomcp-token
gomcp serve --http 192.0.2.10:8765 --token-file ~/.gomcp-token --allowed-hosts 192.0.2.10,mcp-host
```

Clients send `Authorization: Bearer <token>`. In Open WebUI, add an MCP (streamable HTTP)
tool server with the URL `http://192.0.2.10:8765/mcp` and bearer authentication using the token.

See [deploy/](deploy) for the systemd unit, its environment file and the firewall
template. The unit has no sandboxing on purpose: the tools exist to administer the
machine. It passes the root-only token file to the service through `LoadCredential`.

## Configuration

Every flag has a matching `GOMCP_*` environment variable. A flag beats its variable.
`gomcp serve -h` prints the full list.

| Flag | Variable | Default | |
| --- | --- | --- | --- |
| `--http` | `GOMCP_HTTP` | (stdio) | serve HTTP on this address |
| `--token-file` / `--token` | `GOMCP_TOKEN_FILE` / `GOMCP_TOKEN` | | bearer token (required with `--http`) |
| `--allowed-hosts` | `GOMCP_ALLOWED_HOSTS` | any | Host header names to accept (DNS rebinding guard) |
| `--tls-cert`, `--tls-key` | `GOMCP_TLS_CERT`, `GOMCP_TLS_KEY` | | serve HTTPS |
| `--read-only` | `GOMCP_READ_ONLY` | false | turn off `bash`, `write_file`, `edit_file` |
| `--disable` | `GOMCP_DISABLE` | | comma-separated tools to turn off |
| `--sudo` | `GOMCP_SUDO` | false | run `journalctl`, `systemctl` and `ss` through `sudo -n` for a full view |
| `--shell` | `GOMCP_SHELL` | `bash -lc` | the command `bash` runs commands with |
| `--timeout`, `--max-timeout` | `GOMCP_TIMEOUT`, `GOMCP_MAX_TIMEOUT` | 5m, 1h | `bash` timeouts |
| `--max-output` | `GOMCP_MAX_OUTPUT` | 100000 | bytes of text per tool result |
| `--name` | `GOMCP_NAME` | gomcp | server name reported to clients |
| `--instructions-extra` | `GOMCP_INSTRUCTIONS_EXTRA` | | site notes added to the host description, e.g. neighbouring services |
| `--instructions`, `--instructions-file` | `GOMCP_INSTRUCTIONS`, `GOMCP_INSTRUCTIONS_FILE` | generated | replace the host description entirely |
| `--log-level` | `GOMCP_LOG_LEVEL` | info | logs go to stderr, one line per tool call |

Other commands:

```sh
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

CI runs the tests on Linux, macOS and Windows, plus govulncheck, shellcheck and
a cross-build of every release platform. To release, push a tag:
`git tag -a v0.1.0 -m "gomcp v0.1.0" && git push origin v0.1.0`. The
[release workflow](.github/workflows/release.yml) publishes the archives and `SHA256SUMS`.

## License

[MIT](LICENSE)
