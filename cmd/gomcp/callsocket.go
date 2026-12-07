package main

import (
	"context"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// Only the stock installed units automatically hand work across cgroups.
// A site that applies equivalent restrictions to both can select the socket
// explicitly. Otherwise children keep the front's namespace and OS policy.
func callSocket(ctx context.Context, setting string, log *slog.Logger) string {
	if setting != "auto" {
		return setting
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	const root = "/etc/systemd/system/"
	const socket = "/run/gomcp-calls/worker.sock"
	ok := true
	for _, name := range []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"} {
		out, err := exec.CommandContext(check, "/usr/bin/systemctl", "show", "--all", "--property=FragmentPath,DropInPaths,NeedDaemonReload", name).Output()
		if err != nil || !stockUnit(string(out), root+name) {
			ok = false
			break
		}
	}
	if ok && exec.CommandContext(check, "/usr/bin/sha256sum", "--check", "--status", "/etc/gomcp/call-units.sha256").Run() == nil {
		return socket
	}
	log.Warn("using same-unit call workers: installed systemd units are customized or could not be verified")
	return ""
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
