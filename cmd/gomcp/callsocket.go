package main

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// Overridable so tests need neither systemd nor a stock installation.
var (
	systemctlPath = "/usr/bin/systemctl"
	sha256Path    = "/usr/bin/sha256sum"
	unitRoot      = "/etc/systemd/system/"
	unitSums      = "/etc/gomcp/call-units.sha256"
)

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
		out, err := exec.CommandContext(check, systemctlPath, "show", "--all", "--property=FragmentPath,DropInPaths,NeedDaemonReload", name).Output()
		if err != nil || !stockUnit(string(out), unitRoot+name) {
			ok = false
			break
		}
	}
	if ok && exec.CommandContext(check, sha256Path, "--check", "--status", unitSums).Run() == nil {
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
