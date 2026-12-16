package main

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// Overridable so tests need neither systemd nor a stock installation. These
// are functions rather than command paths: a suite path must hold on hosts
// without /usr/bin (macOS) and on Windows, where a shebang script is not
// executable on its own.
var (
	unitProperties = showUnitProperties
	checksumOK     = unitsChecksumOK
	unitRoot       = "/etc/systemd/system/"
	unitSums       = "/etc/gomcp/call-units.sha256"
)

// showUnitProperties runs systemctl show for one unit.
func showUnitProperties(ctx context.Context, name string) (string, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "show", "--all", "--property=FragmentPath,DropInPaths,NeedDaemonReload", name).Output()
	return string(out), err
}

// unitsChecksumOK reports whether the installed units still match the hashes
// recorded at install time.
func unitsChecksumOK(ctx context.Context) bool {
	return exec.CommandContext(ctx, "/usr/bin/sha256sum", "--check", "--status", unitSums).Run() == nil
}

// errOtherSettings means the installed units are not the stock ones, so a
// socket worker would not share the front's settings. It is recoverable: the
// worker can run in the front's own unit instead.
var errOtherSettings = errors.New("installed systemd units are customized or could not be verified")

// Only the stock installed units automatically hand work across cgroups.
// A site that applies equivalent restrictions to both can select the socket
// explicitly. Otherwise children keep the front's namespace and OS policy.
func callSocket(ctx context.Context, setting string, log *slog.Logger) (string, error) {
	if setting != "auto" {
		return setting, nil
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	const socket = "/run/gomcp-calls/worker.sock"
	ok := true
	for _, name := range []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"} {
		out, err := unitProperties(check, name)
		if err != nil || !stockUnit(out, unitRoot+name) {
			ok = false
			break
		}
	}
	if ok && checksumOK(check) {
		return socket, nil
	}
	return "", errOtherSettings
}

func stockUnit(properties, fragment string) bool {
	values := make(map[string]string)
	for _, line := range strings.Split(properties, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			values[key] = value
		}
	}
	dropins, ok := values["DropInPaths"]
	return ok && dropins == "" && values["FragmentPath"] == fragment && values["NeedDaemonReload"] == "no"
}
