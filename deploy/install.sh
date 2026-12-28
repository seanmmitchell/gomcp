#!/bin/sh
# Install gomcp as a systemd service serving streamable HTTP.
#
#   sudo ./install.sh --user localadmin [--listen 192.0.2.10:8765] [--allow 192.0.2.20]...
#
# Options:
#   --user NAME       account the tools run as (default: $SUDO_USER)
#   --listen ADDR     address:port to serve on, e.g. [::1]:8765 (default: this host's first IPv4 address, port 8765);
#                     with a kept gomcp.env it must equal its GOMCP_HTTP, unless --force
#   --tls-cert PATH   absolute certificate chain path (requires --tls-key)
#   --tls-key PATH    absolute private key path readable by the service
#   --allow IP        client (IPv4 or IPv6) allowed through the nftables firewall
#                     (repeat for more); replaces the allow-list of an earlier install
#   --no-firewall     remove the firewall an earlier install set up
#   --binary PATH     gomcp binary to install (default: gomcp next to this script, or in PATH)
#   --force           overwrite an existing /etc/gomcp/gomcp.env
#
# Re-running upgrades the binary and replaces the installed units from the
# templates. On systemd 247 and later, if /etc/gomcp/audit-dsn exists, both
# services load it as the audit-dsn credential. The installer keeps the token,
# the settings in gomcp.env and the firewall, and sets the owner and mode of
# the token and gomcp.env again. It warns when a group or others could read the kept
# token, or its group is not root (as earlier installs left it, readable by
# that group); remove /etc/gomcp/token before a run for a new one. A firewall
# written by install.sh moves to the port gomcp.env listens on; a
# hand-written gomcp.nft is kept as is.
# A kept gomcp.env must give GOMCP_READ_ONLY, GOMCP_AUDIT_REQUIRED and
# GOMCP_AUDIT_MIGRATE as plain true or false (no comment after the value),
# or the upgraded gomcp does not start.
# Without --allow, and with no earlier firewall, no firewall is installed.
# Run from an extracted release archive or a checkout (after `make build`).
set -eu

user="${SUDO_USER:-}"
listen=""
tls_cert=""
tls_key=""
allow=""
binary=""
force=0
nofw=0
here="$(cd "$(dirname "$0")" && pwd)"
env_file=/etc/gomcp/gomcp.env
nft_file=/etc/gomcp/gomcp.nft
token_file=/etc/gomcp/token

die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--user) user="${2:?--user needs a name}"; shift 2 ;;
	--listen) listen="${2:?--listen needs address:port}"; shift 2 ;;
	--tls-cert) tls_cert="${2:?--tls-cert needs a path}"; shift 2 ;;
	--tls-key) tls_key="${2:?--tls-key needs a path}"; shift 2 ;;
	--allow) allow="$allow${allow:+, }${2:?--allow needs an IP}"; shift 2 ;;
	--no-firewall) nofw=1; shift ;;
	--binary) binary="${2:?--binary needs a path}"; shift 2 ;;
	--force) force=1; shift ;;
	-h | --help) awk 'NR > 1 && !/^#/ { exit } NR > 1 { sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done
[ "$nofw" -eq 0 ] || [ -z "$allow" ] || die "--allow and --no-firewall conflict"

[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
command -v systemctl >/dev/null || die "systemd is required"
command -v tmux >/dev/null || echo "install.sh: note: tmux is not installed, so background jobs get no terminal to attach to (apt install tmux)" >&2
[ -n "$user" ] || die "--user is required"
id "$user" >/dev/null 2>&1 || die "no such user: $user"

# daemon-reload preserves both a listening socket and a running worker.
# Inspect their live owners before changing any files. An account change
# needs a drained worker and a fresh socket inode owned by the new UID.
uid="$(id -u "$user")"
account_change() {
	die "before installing as $user, let active calls and background jobs finish, then run 'systemctl stop gomcp.service gomcp-calls.socket gomcp-calls.service' and rerun install.sh ($1)"
}
for unit in gomcp-calls.socket gomcp-calls.service; do
	state="$(systemctl is-active "$unit" || true)"
	case "$state" in
	inactive | failed | unknown) continue ;;
	active)
		case "$unit" in
		*.socket) owner="$(stat -L -c %u /run/gomcp-calls/worker.sock 2>/dev/null || true)" ;;
		*.service)
			pid="$(systemctl show "$unit" -p MainPID --value)"
			owner="$(ps -o euid= -p "$pid" 2>/dev/null | tr -d '[:space:]')"
			;;
		esac
		[ "$owner" = "$uid" ] || account_change "$unit owner differs or cannot be verified"
		;;
	activating | deactivating | reloading) die "$unit is $state; retry when it settles" ;;
	*) die "could not determine the state of $unit" ;;
	esac
done

# Find the binary.
if [ -z "$binary" ]; then
	for b in "$here/gomcp" "$here/../gomcp" "$here/../bin/gomcp" "$(command -v gomcp || true)"; do
		if [ -n "$b" ] && [ -x "$b" ]; then binary="$b"; break; fi
	done
fi
[ -n "$binary" ] && [ -x "$binary" ] || die "no gomcp binary found; pass --binary"

# New paths go on individual systemd EnvironmentFile lines.
for path in "$tls_cert" "$tls_key"; do
	case "$path" in
	'') ;;
	*[!a-zA-Z0-9_./+-]*) die "use simple absolute paths without spaces for TLS files" ;;
	/*) ;;
	*) die "TLS paths must be absolute" ;;
	esac
done

# Read the last assignment, allowing one pair of enclosing quotes. Interior
# spaces and quotes are part of the path and must survive the comparison.
kept_tls_path() {
	value="$(sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$env_file" | tail -n 1 | sed 's/[[:space:]]*$//')"
	case "$value" in
	\"*\" | \'*\') value=${value#?}; value=${value%?} ;;
	esac
	printf '%s\n' "$value"
}

# A kept gomcp.env decides the address gomcp listens on, so the firewall
# below must guard that port, not --listen or the default.
if [ -f "$env_file" ] && [ "$force" -ne 1 ]; then
	# As systemd reads it: spaces around = allowed; quotes, blanks and a CR
	# (a file saved with CRLF line ends) stripped.
	kept="$(sed -n 's/^[[:space:]]*GOMCP_HTTP[[:space:]]*=[[:space:]]*//p' "$env_file" | tail -n 1 | tr -d "\"' \t\r")"
	[ -n "$kept" ] || die "$env_file sets no GOMCP_HTTP; set it, or pass --force to rewrite the file"
	if [ -n "$listen" ] && [ "$listen" != "$kept" ]; then
		die "--listen $listen differs from GOMCP_HTTP=$kept in $env_file; pass --force to replace the file"
	fi
	listen="$kept"
	kept_cert="$(kept_tls_path GOMCP_TLS_CERT)"
	kept_key="$(kept_tls_path GOMCP_TLS_KEY)"
	if [ -n "$tls_cert$tls_key" ] && { [ "$tls_cert" != "$kept_cert" ] || [ "$tls_key" != "$kept_key" ]; }; then
		die "TLS options differ from $env_file, edit the file or pass --force to replace it"
	fi
	tls_cert="$kept_cert"
	tls_key="$kept_key"
fi
if [ -n "$tls_cert$tls_key" ]; then
	[ -n "$tls_cert" ] && [ -n "$tls_key" ] || die "TLS needs both --tls-cert and --tls-key"
fi

# Default listen address: the first global IPv4 address.
if [ -z "$listen" ]; then
	ip4="$(ip -4 -o addr show scope global 2>/dev/null | awk '{split($4, a, "/"); print a[1]; exit}')"
	[ -n "$ip4" ] || die "could not find an IPv4 address; pass --listen"
	listen="$ip4:8765"
fi
host="${listen%:*}"
port="${listen##*:}"
# The port goes into the firewall rules: anything but a plain port number
# (an inline comment, a missing port) would break them or, worse, leave
# rules with no verdict that load fine and filter nothing.
case "$listen" in
*:*) ;;
*) die "the listen address '$listen' needs host:port (from --listen or GOMCP_HTTP in $env_file)" ;;
esac
case "$host" in
'['*']') ;;
*:*) die "IPv6 listen addresses need brackets, for example [::1]:8765" ;;
esac
case "$port" in
'' | 0* | *[!0-9]*) die "no valid port in the listen address '$listen' (from --listen or GOMCP_HTTP in $env_file)" ;;
esac
[ "${#port}" -le 5 ] && [ "$port" -le 65535 ] || die "port $port is out of range (1-65535)"

# Every global address of this host, one per line.
addresses() {
	ip -o addr show scope global 2>/dev/null | awk '{split($4, a, "/"); print a[1]}'
}

# The Host allow-list and the URL clients use. A wildcard listen address
# (0.0.0.0, ::, or none) accepts connections on every address, so clients
# may name any of them.
case "$host" in
'' | 0.0.0.0 | '[::]' | '*')
	hosts="$(addresses | paste -sd, -)"
	hosts="${hosts:+$hosts,}localhost,127.0.0.1,::1,$(hostname)"
	url_host="$(addresses | head -n 1)"
	case "$url_host" in
	'') url_host=localhost ;;
	*:*) url_host="[$url_host]" ;;
	esac
	;;
*)
	hosts="$host,$(hostname)"
	url_host="$host"
	;;
esac
fqdn="$(hostname -f 2>/dev/null || true)"
[ -n "$fqdn" ] && [ "$fqdn" != "$(hostname)" ] && hosts="$hosts,$fqdn"
scheme=http
if [ -n "$tls_cert" ]; then
	scheme=https
else
	case "$host" in
	localhost | 127.0.0.1 | '[::1]') ;;
	*) echo "install.sh: warning: HTTP bearer tokens and traffic will be unencrypted" >&2 ;;
	esac
fi
url="$scheme://$url_host:$port"

unit_src="$here/systemd/gomcp.service"
env_src="$here/systemd/gomcp.env.example"
[ -f "$unit_src" ] || die "missing $unit_src"
install -d -m 0755 /etc/gomcp

# The firewall is worked out and checked before anything is installed, so a
# rejected rule set leaves the binary, gomcp.env, the unit and gomcp.nft as
# they were. It is written from --allow, else an earlier install's is kept
# (an installer-written one moved to the new port), so an upgrade never
# drops it silently. New rules go to gomcp.nft.new until they are applied.
firewall=0
nft_new="$nft_file.new"
rm -f "$nft_new"
fail_fw() { rm -f "$nft_new"; die "$@"; }
if [ "$nofw" -eq 1 ]; then
	:
elif [ -n "$allow" ]; then
	command -v nft >/dev/null || die "--allow needs nftables (nft)"
	# IPv6 clients need an ip6 saddr rule of their own.
	allow4="" allow6=""
	for a in $(echo "$allow" | tr ',' ' '); do
		case "$a" in
		*:*) allow6="$allow6${allow6:+, }$a" ;;
		*) allow4="$allow4${allow4:+, }$a" ;;
		esac
	done
	{
		echo "# Written by gomcp install.sh: only these clients may reach the MCP port."
		echo "table inet gomcp {"
		echo "  chain input {"
		echo "    type filter hook input priority 0; policy accept;"
		echo "    tcp dport $port iifname \"lo\" accept"
		[ -z "$allow4" ] || echo "    tcp dport $port ip saddr { $allow4 } accept comment \"MCP clients\""
		[ -z "$allow6" ] || echo "    tcp dport $port ip6 saddr { $allow6 } accept comment \"MCP clients\""
		echo "    tcp dport $port drop"
		echo "  }"
		echo "}"
	} >"$nft_new"
	firewall=1
	fw_msg="Writing $nft_file: port $port only from loopback and $allow"
elif [ -f "$nft_file" ]; then
	command -v nft >/dev/null || die "$nft_file exists but nft is missing; reinstall nftables or pass --no-firewall"
	# The MCP port of an installer-written file is the one its "MCP clients"
	# rule names; only that port number is changed, not other rules' ports.
	old=""
	if grep -q '^# Written by gomcp install.sh' "$nft_file"; then
		old="$(sed -n 's/^[[:space:]]*tcp dport \([0-9][0-9]*\) ip6\{0,1\} saddr .* comment "MCP clients"[[:space:]]*$/\1/p' "$nft_file" | head -n 1)"
	fi
	if [ -n "$old" ]; then
		sed "s/tcp dport $old\([^0-9]\)/tcp dport $port\1/" "$nft_file" >"$nft_new"
		fw_msg="Keeping the firewall in $nft_file, for port $port (--allow replaces it, --no-firewall removes it)"
	else
		fw_msg="Keeping the firewall in $nft_file unchanged (not as install.sh writes it: check that it guards port $port)"
	fi
	firewall=1
fi
if [ "$firewall" -eq 1 ]; then
	if [ -f "$nft_new" ]; then
		nft -c -f "$nft_new" || fail_fw "the new firewall rules do not load; nothing was changed"
	else
		nft -c -f "$nft_file" || die "the firewall rules in $nft_file do not load; nothing was changed"
	fi
fi

# systemd before 247 has no LoadCredential: the service then reads the token
# file itself, so the file is given to the service user alone (never to a
# group, which may be shared with other users).
sdver="$(systemctl --version 2>/dev/null | awk 'NR == 1 {print $2 + 0}')"

echo "Installing $binary as /usr/local/bin/gomcp"
install -m 0755 "$binary" /usr/local/bin/gomcp.new
mv -f /usr/local/bin/gomcp.new /usr/local/bin/gomcp

# A new token goes to a new file, so an existing empty file cannot lend it a
# wider mode. The owner and mode are set again on every run, so they follow
# a systemd upgrade, another --user, or a file made by hand. A kept token
# that its group or others could read (earlier installs on systemd before
# 247 gave it to the --user's group, mode 0640) may have been copied, and
# narrowing the file does not take it back: that gets a warning. So does
# one whose group is not root even at mode 0600 or 0400, as it was most
# likely narrowed by hand after such an install; this installer gives the
# token group root.
if [ ! -s "$token_file" ]; then
	echo "Creating the bearer token in $token_file"
	rm -f "$token_file.new"
	(umask 077 && /usr/local/bin/gomcp token >"$token_file.new")
	mv -f "$token_file.new" "$token_file"
else
	tmode="$(stat -L -c %a "$token_file")"
	tgroup="$(stat -L -c %g "$token_file")"
	if [ $((0$tmode & 044)) -ne 0 ] || [ "$tgroup" -ne 0 ]; then
		echo "install.sh: warning: $token_file was mode $tmode with group $tgroup, so its group or other users can read the token or may have read it before it was narrowed, and a copy of it still works. For a new one, remove $token_file, run install.sh again and give the clients the new token." >&2
	fi
fi
if [ "${sdver:-0}" -lt 247 ]; then
	echo "systemd ${sdver:-?} has no LoadCredential: making $token_file readable by $user only"
	chmod 0400 "$token_file"
	chown "$user:0" "$token_file"
else
	chown 0:0 "$token_file"
	chmod 0600 "$token_file"
fi

# gomcp.env is root-only too: systemd reads it as root, and it may hold a
# secret (GOMCP_TOKEN, or a GOMCP_AUDIT_DSN with a password). A kept file
# is made root-only as well.
if [ ! -f "$env_file" ] || [ "$force" -eq 1 ]; then
	echo "Writing $env_file (listen $listen)"
	rm -f "$env_file.new"
	(umask 077 && sed -e "s|^GOMCP_HTTP=.*|GOMCP_HTTP=$listen|" \
		-e "s|^GOMCP_ALLOWED_HOSTS=.*|GOMCP_ALLOWED_HOSTS=$hosts|" \
		"$env_src" >"$env_file.new")
	if [ -n "$tls_cert" ]; then
		printf '\nGOMCP_TLS_CERT=%s\nGOMCP_TLS_KEY=%s\n' "$tls_cert" "$tls_key" >>"$env_file.new"
	fi
	mv -f "$env_file.new" "$env_file"
else
	echo "Keeping $env_file, listening on $listen (--force replaces it)"
fi
chown 0:0 "$env_file"
chmod 0600 "$env_file"

# The call socket is private to the service account. Its execution unit
# is independent of the transport and keeps systemd's cgroup stop policy.
sed "s|^SocketUser=.*|SocketUser=$user|" "$here/systemd/gomcp-calls.socket" >/etc/systemd/system/gomcp-calls.socket
credential_rule=''
if [ "${sdver:-0}" -lt 247 ]; then
	credential_rule='s|^LoadCredential=token:.*|Environment=GOMCP_TOKEN_FILE=/etc/gomcp/token|'
elif [ -f /etc/gomcp/audit-dsn ]; then
	credential_rule='s|^#LoadCredential=audit-dsn:|LoadCredential=audit-dsn:|'
fi
sed -e "s|^User=.*|User=$user|" -e "$credential_rule" "$here/systemd/gomcp-calls.service" >/etc/systemd/system/gomcp-calls.service
sed -e "s|^User=.*|User=$user|" -e "$credential_rule" "$unit_src" >/etc/systemd/system/gomcp.service.new
dropin=/etc/systemd/system/nftables.service.d/gomcp.conf
if [ "$nofw" -eq 1 ]; then
	if [ -f "$nft_file" ]; then
		echo "Removing the firewall ($nft_file and the inet gomcp table)"
		rm -f "$nft_file"
		nft delete table inet gomcp 2>/dev/null || true
	fi
	rm -f "$dropin"
elif [ "$firewall" -eq 1 ]; then
	echo "$fw_msg"
	[ ! -f "$nft_new" ] || mv -f "$nft_new" "$nft_file"
	sed -i 's|^#ExecStartPre=|ExecStartPre=|' /etc/systemd/system/gomcp.service.new
	# Reload the table whenever nftables.service flushes the ruleset.
	if [ -f "$here/systemd/nftables-gomcp.conf" ]; then
		install -d -m 0755 "${dropin%/*}"
		install -m 0644 "$here/systemd/nftables-gomcp.conf" "$dropin"
	fi
fi
mv -f /etc/systemd/system/gomcp.service.new /etc/systemd/system/gomcp.service

# These public fragments must be readable even when the installer used umask 077.
chmod 0644 /etc/systemd/system/gomcp.service /etc/systemd/system/gomcp-calls.service /etc/systemd/system/gomcp-calls.socket
# Automatic cross-unit execution requires these exact units and no drop-ins.
sha256sum /etc/systemd/system/gomcp.service /etc/systemd/system/gomcp-calls.service \
	/etc/systemd/system/gomcp-calls.socket >/etc/gomcp/call-units.sha256
chmod 0644 /etc/gomcp/call-units.sha256
systemctl daemon-reload
systemctl enable gomcp >/dev/null 2>&1
systemctl restart gomcp
sleep 1
if systemctl is-active --quiet gomcp; then
	echo
	echo "gomcp is running as $user: $url/mcp"
	echo "Bearer token: sudo cat /etc/gomcp/token"
	echo "Health check: curl $url/healthz"
	echo "Logs:         journalctl -u gomcp -f"
else
	journalctl -u gomcp -n 20 --no-pager >&2 || true
	die "gomcp did not start"
fi
