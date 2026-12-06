#!/bin/sh
# Install gomcp as a systemd service serving streamable HTTP.
#
#   sudo ./install.sh --user localadmin [--listen 192.0.2.10:8765] [--allow 192.0.2.20]...
#
# Options:
#   --user NAME       account the tools run as (default: $SUDO_USER)
#   --listen ADDR     address:port to serve on (default: this host's first IPv4 address, port 8765)
#   --allow IP        client allowed through the nftables firewall (repeat for more);
#                     replaces the allow-list of an earlier install
#   --no-firewall     remove the firewall an earlier install set up
#   --binary PATH     gomcp binary to install (default: gomcp next to this script, or in PATH)
#   --force           overwrite an existing /etc/gomcp/gomcp.env
#
# Re-running upgrades the binary and unit and keeps the token, the settings
# in gomcp.env and the firewall. A firewall written by install.sh moves to
# the port gomcp.env listens on; a hand-written gomcp.nft is kept as is.
# Without --allow, and with no earlier firewall, no firewall is installed.
# Run from an extracted release archive or a checkout (after `make build`).
set -eu

user="${SUDO_USER:-}"
listen=""
allow=""
binary=""
force=0
nofw=0
here="$(cd "$(dirname "$0")" && pwd)"
env_file=/etc/gomcp/gomcp.env
nft_file=/etc/gomcp/gomcp.nft

die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--user) user="${2:?--user needs a name}"; shift 2 ;;
	--listen) listen="${2:?--listen needs address:port}"; shift 2 ;;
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

# Find the binary.
if [ -z "$binary" ]; then
	for b in "$here/gomcp" "$here/../gomcp" "$here/../bin/gomcp" "$(command -v gomcp || true)"; do
		if [ -n "$b" ] && [ -x "$b" ]; then binary="$b"; break; fi
	done
fi
[ -n "$binary" ] && [ -x "$binary" ] || die "no gomcp binary found; pass --binary"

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
fi

# Default listen address: the first global IPv4 address.
if [ -z "$listen" ]; then
	ip4="$(ip -4 -o addr show scope global 2>/dev/null | awk '{split($4, a, "/"); print a[1]; exit}')"
	[ -n "$ip4" ] || die "could not find an IPv4 address; pass --listen"
	listen="$ip4:8765"
fi
host="${listen%:*}"
port="${listen##*:}"
# The port goes into the firewall rules: anything but digits (an inline
# comment, a missing port) would break them or, worse, leave rules with no
# verdict that load fine and filter nothing.
case "$port" in
'' | *[!0-9]*) die "no valid port in the listen address '$listen' (from --listen or GOMCP_HTTP in $env_file)" ;;
esac

unit_src="$here/systemd/gomcp.service"
env_src="$here/systemd/gomcp.env.example"
[ -f "$unit_src" ] || die "missing $unit_src"

echo "Installing $binary as /usr/local/bin/gomcp"
install -m 0755 "$binary" /usr/local/bin/gomcp.new
mv -f /usr/local/bin/gomcp.new /usr/local/bin/gomcp
install -d -m 0755 /etc/gomcp

if [ ! -s /etc/gomcp/token ]; then
	echo "Creating the bearer token in /etc/gomcp/token (root-only)"
	(umask 077 && /usr/local/bin/gomcp token >/etc/gomcp/token)
fi

if [ ! -f "$env_file" ] || [ "$force" -eq 1 ]; then
	hosts="$host,$(hostname)"
	fqdn="$(hostname -f 2>/dev/null || true)"
	[ -n "$fqdn" ] && [ "$fqdn" != "$(hostname)" ] && hosts="$hosts,$fqdn"
	echo "Writing $env_file (listen $listen)"
	sed -e "s|^GOMCP_HTTP=.*|GOMCP_HTTP=$listen|" \
		-e "s|^GOMCP_ALLOWED_HOSTS=.*|GOMCP_ALLOWED_HOSTS=$hosts|" \
		"$env_src" >"$env_file"
	chmod 0644 "$env_file"
else
	echo "Keeping $env_file, listening on $listen (--force replaces it)"
fi

sed "s|^User=.*|User=$user|" "$unit_src" >/etc/systemd/system/gomcp.service.new

# The firewall: written from --allow, else an earlier install's is kept
# (with its port updated), so an upgrade never drops it silently. New
# rules go to gomcp.nft.new and replace gomcp.nft only once they load.
firewall=0
nft_new="$nft_file.new"
rm -f "$nft_new"
if [ "$nofw" -eq 1 ]; then
	if [ -f "$nft_file" ]; then
		echo "Removing the firewall ($nft_file and the inet gomcp table)"
		rm -f "$nft_file"
		nft delete table inet gomcp 2>/dev/null || true
	fi
elif [ -n "$allow" ]; then
	command -v nft >/dev/null || die "--allow needs nftables (nft)"
	echo "Writing $nft_file: port $port only from loopback and $allow"
	cat >"$nft_new" <<EOF
# Written by gomcp install.sh: only these clients may reach the MCP port.
table inet gomcp {
  chain input {
    type filter hook input priority 0; policy accept;
    tcp dport $port iifname "lo" accept
    tcp dport $port ip saddr { $allow } accept comment "MCP clients"
    tcp dport $port drop
  }
}
EOF
	firewall=1
elif [ -f "$nft_file" ]; then
	command -v nft >/dev/null || die "$nft_file exists but nft is missing; reinstall nftables or pass --no-firewall"
	if grep -q '^# Written by gomcp install.sh' "$nft_file"; then
		echo "Keeping the firewall in $nft_file for port $port (--allow replaces it, --no-firewall removes it)"
		sed "s/tcp dport [0-9][0-9]*/tcp dport $port/" "$nft_file" >"$nft_new"
	else
		echo "Keeping the firewall in $nft_file unchanged (not written by install.sh: check that it guards port $port)"
	fi
	firewall=1
fi
if [ "$firewall" -eq 1 ]; then
	if [ -f "$nft_new" ]; then
		nft -c -f "$nft_new" || die "the new firewall rules in $nft_new do not load; $nft_file is unchanged"
		mv -f "$nft_new" "$nft_file"
	else
		nft -c -f "$nft_file" || die "the firewall rules in $nft_file do not load"
	fi
	sed -i 's|^#ExecStartPre=|ExecStartPre=|' /etc/systemd/system/gomcp.service.new
fi
mv -f /etc/systemd/system/gomcp.service.new /etc/systemd/system/gomcp.service

systemctl daemon-reload
systemctl enable gomcp >/dev/null 2>&1
systemctl restart gomcp
sleep 1
if systemctl is-active --quiet gomcp; then
	echo
	echo "gomcp is running as $user: http://$listen/mcp"
	echo "Bearer token: sudo cat /etc/gomcp/token"
	echo "Health check: curl http://$listen/healthz"
	echo "Logs:         journalctl -u gomcp -f"
else
	journalctl -u gomcp -n 20 --no-pager >&2 || true
	die "gomcp did not start"
fi
