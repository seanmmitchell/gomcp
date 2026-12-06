#!/bin/sh
# Install gomcp as a systemd service serving streamable HTTP.
#
#   sudo ./install.sh --user localadmin [--listen 192.0.2.10:8765] [--allow 192.0.2.20]...
#
# Options:
#   --user NAME       account the tools run as (default: $SUDO_USER)
#   --listen ADDR     address:port to serve on (default: this host's first IPv4 address, port 8765)
#   --allow IP        client allowed through the nftables firewall (repeat for more);
#                     without --allow no firewall is installed
#   --binary PATH     gomcp binary to install (default: gomcp next to this script, or in PATH)
#   --force           overwrite an existing /etc/gomcp/gomcp.env
#
# Re-running upgrades the binary and unit and keeps the token and settings.
# Run from an extracted release archive or a checkout (after `make build`).
set -eu

user="${SUDO_USER:-}"
listen=""
allow=""
binary=""
force=0
here="$(cd "$(dirname "$0")" && pwd)"

die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--user) user="${2:?--user needs a name}"; shift 2 ;;
	--listen) listen="${2:?--listen needs address:port}"; shift 2 ;;
	--allow) allow="$allow${allow:+, }${2:?--allow needs an IP}"; shift 2 ;;
	--binary) binary="${2:?--binary needs a path}"; shift 2 ;;
	--force) force=1; shift ;;
	-h | --help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done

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

# Default listen address: the first global IPv4 address.
if [ -z "$listen" ]; then
	ip4="$(ip -4 -o addr show scope global 2>/dev/null | awk '{split($4, a, "/"); print a[1]; exit}')"
	[ -n "$ip4" ] || die "could not find an IPv4 address; pass --listen"
	listen="$ip4:8765"
fi
host="${listen%:*}"
port="${listen##*:}"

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

if [ ! -f /etc/gomcp/gomcp.env ] || [ "$force" -eq 1 ]; then
	hosts="$host,$(hostname)"
	fqdn="$(hostname -f 2>/dev/null || true)"
	[ -n "$fqdn" ] && [ "$fqdn" != "$(hostname)" ] && hosts="$hosts,$fqdn"
	echo "Writing /etc/gomcp/gomcp.env (listen $listen)"
	sed -e "s|^GOMCP_HTTP=.*|GOMCP_HTTP=$listen|" \
		-e "s|^GOMCP_ALLOWED_HOSTS=.*|GOMCP_ALLOWED_HOSTS=$hosts|" \
		"$env_src" >/etc/gomcp/gomcp.env
	chmod 0644 /etc/gomcp/gomcp.env
else
	echo "Keeping /etc/gomcp/gomcp.env (--force replaces it)"
fi

sed "s|^User=.*|User=$user|" "$unit_src" >/etc/systemd/system/gomcp.service.new

if [ -n "$allow" ]; then
	command -v nft >/dev/null || die "--allow needs nftables (nft)"
	echo "Writing /etc/gomcp/gomcp.nft: port $port only from loopback and $allow"
	cat >/etc/gomcp/gomcp.nft <<EOF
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
	nft -c -f /etc/gomcp/gomcp.nft || die "the generated firewall rules do not load"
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
