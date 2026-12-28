package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// unitName accepts systemd unit names and globs (no leading dash, no spaces).
var unitName = regexp.MustCompile(`^[A-Za-z0-9@_.:\\*?\[\]][A-Za-z0-9@_.:\\*?\[\]-]*$`)

// priority accepts journalctl priorities: names, 0-7 and ranges such as err..warning.
var priority = regexp.MustCompile(`^(emerg|alert|crit|err|warning|notice|info|debug|[0-7])(\.\.(emerg|alert|crit|err|warning|notice|info|debug|[0-7]))?$`)

type serviceIn struct {
	toolJobOptions
	Name  string `json:"name,omitempty" jsonschema:"service or unit name, e.g. ssh or nginx.service; empty lists services"`
	State string `json:"state,omitempty" jsonschema:"when listing: unit states to include, comma-separated (default running,failed; all for every loaded service)"`
	Lines int    `json:"lines,omitempty" jsonschema:"recent log lines to include with a single service (default 20)"`
}

type journalIn struct {
	toolJobOptions
	patternOptions
	Unit     string `json:"unit,omitempty" jsonschema:"only this systemd unit, e.g. ssh or nginx.service"`
	Lines    int    `json:"lines,omitempty" jsonschema:"most recent entries to return (default 100, max 10000)"`
	Since    string `json:"since,omitempty" jsonschema:"start time as journalctl accepts it, e.g. '1 hour ago', today, '2026-12-01 10:00'"`
	Until    string `json:"until,omitempty" jsonschema:"end time, same formats as since"`
	Priority string `json:"priority,omitempty" jsonschema:"most verbose priority to include: emerg, alert, crit, err, warning, notice, info, debug (or 0-7)"`
	Grep     string `json:"grep,omitempty" jsonschema:"only entries whose message matches this regular expression"`
	Boot     bool   `json:"boot,omitempty" jsonschema:"only entries from the current boot"`
	Kernel   bool   `json:"kernel,omitempty" jsonschema:"only kernel messages (dmesg)"`
}

func (r *registry) addServices() {
	addJobTool(r, &mcp.Tool{
		Name:  "service_status",
		Title: "Service status",
		Description: "Status of a systemd service (state, enablement, main PID, restarts, memory, recent log " +
			"lines), or with no name a list of services, running and failed by default. Falls back to " +
			"`service` on hosts without systemd. Read-only: start, stop and restart through bash.",
	}, false, r.serviceStatus)

	addJobTool(r, &mcp.Tool{
		Name:  "journal",
		Title: "Read the system journal",
		Description: "Read recent systemd journal entries (journalctl), optionally for one unit, a time " +
			"window, a minimum priority or a message pattern. Without journald it reads /var/log/syslog or " +
			"/var/log/messages instead.",
	}, false, r.journal)
}

// sudo reports whether privileged helpers should go through sudo -n.
func (r *registry) sudo() bool { return r.cfg.Sudo && !isRoot() && have("sudo") }

func (r *registry) serviceStatus(ctx context.Context, in serviceIn) (string, error) {
	if in.Name != "" && !unitName.MatchString(in.Name) {
		return "", fmt.Errorf("%q is not a valid unit name", in.Name)
	}
	o := runOpts{Timeout: 30 * time.Second, Max: r.cfg.MaxOutput, Sudo: r.sudo()}
	if !systemd() {
		if !have("service") {
			return "", errors.New("neither systemctl nor service is available on this host")
		}
		args := []string{"--status-all"}
		if in.Name != "" {
			args = []string{in.Name, "status"}
		}
		res, err := run(ctx, o, "service", args...)
		if err != nil {
			return "", err
		}
		return serviceReport("service", res, o.Timeout), nil
	}

	if in.Name == "" {
		state := in.State
		if state == "" {
			state = "running,failed"
		}
		args := []string{"list-units", "--type=service", "--no-pager", "--no-legend", "--plain"}
		if state == "all" {
			args = append(args, "--all")
		} else {
			if !regexp.MustCompile(`^[a-z,-]+$`).MatchString(state) {
				return "", fmt.Errorf("state %q is not a comma-separated list of unit states", state)
			}
			args = append(args, "--state="+state)
		}
		out, err := output(ctx, o, "systemctl", args...)
		if err != nil {
			return "", err
		}
		out = strings.TrimRight(out, "\n")
		n := 0
		if out != "" {
			n = strings.Count(out, "\n") + 1
		}
		return fmt.Sprintf("UNIT LOAD ACTIVE SUB DESCRIPTION\n%s\n[%d services, state %s]", out, n, state), nil
	}

	props, err := output(ctx, o, "systemctl", "show", "--no-pager",
		"-p", "Id,Description,LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp,NRestarts,MemoryCurrent,FragmentPath",
		"--", in.Name)
	if err != nil {
		return "", err
	}
	units, err := checkedShowBlocks(props)
	if err != nil {
		return "", err
	}
	// A glob (ssh*) shows every loaded unit it matches, one block of
	// properties each, separated by a blank line; none is printed when
	// nothing matches.
	if len(units) == 0 || len(units) == 1 && units[0]["LoadState"] == "not-found" {
		return "", fmt.Errorf("unit %s not found (list services with an empty name)", in.Name)
	}
	var b strings.Builder
	field := func(k, v string) {
		if v != "" && v != "[not set]" && v != "infinity" {
			fmt.Fprintf(&b, "%-10s %s\n", k+":", v)
		}
	}
	for i, kv := range units {
		if i > 0 {
			b.WriteString("\n")
		}
		field("unit", kv["Id"]+" - "+kv["Description"])
		field("state", kv["ActiveState"]+" ("+kv["SubState"]+")")
		field("enabled", kv["UnitFileState"])
		if kv["MainPID"] != "0" {
			field("main pid", kv["MainPID"])
		}
		field("since", kv["ActiveEnterTimestamp"])
		field("restarts", kv["NRestarts"])
		if n, err := strconv.ParseInt(kv["MemoryCurrent"], 10, 64); err == nil {
			field("memory", humanSize(n)+"B")
		}
		field("file", kv["FragmentPath"])
	}

	lines := in.Lines
	if lines <= 0 {
		lines = 20
	}
	// systemctl status exits 3 for an inactive unit: not an error here.
	res, err := run(ctx, o, "systemctl", "status", "--no-pager", "--full", "--lines="+strconv.Itoa(min(lines, 1000)), "--", in.Name)
	if err == nil {
		b.WriteString("\n")
		b.WriteString(serviceReport("systemctl status", res, o.Timeout))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func serviceReport(name string, res result, limit time.Duration) string {
	text := strings.TrimRight(res.Output, "\n")
	if res.TimedOut {
		if text != "" {
			text += "\n"
		}
		text += fmt.Sprintf("[%s timed out after %s, output may be incomplete]", name, limit)
	} else if name == "service" {
		text += fmt.Sprintf("\n[service exit code %d]", res.ExitCode)
	}
	return text
}

// capWriter puts this marker on its own line. Real property lines contain '='.
var showClipped = regexp.MustCompile(`(?m)^\.\.\. \[[0-9]+ bytes elided\] \.\.\.$`)

func checkedShowBlocks(props string) ([]map[string]string, error) {
	if showClipped.MatchString(props) {
		return nil, errors.New("systemctl show reached the output limit: narrow the unit name or increase --max-output")
	}
	return parseShowBlocks(props), nil
}

// parseShowBlocks splits `systemctl show` output into one map of
// properties per unit.
func parseShowBlocks(out string) []map[string]string {
	var units []map[string]string
	var kv map[string]string
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(l, "\r"), "=")
		if !ok {
			kv = nil // a blank line ends a unit's block
			continue
		}
		if kv == nil {
			kv = map[string]string{}
			units = append(units, kv)
		}
		kv[k] = v
	}
	return units
}

const noJournalEntries = "-- No entries --"

func (r *registry) journalOptions() runOpts {
	// Classify an empty grep result before the tool's output budget clips
	// the marker. Allow either LF or CRLF from the helper.
	return runOpts{Timeout: 60 * time.Second, Max: max(r.cfg.MaxOutput, len(noJournalEntries+"\r\n")), Sudo: r.sudo()}
}

func (r *registry) journal(ctx context.Context, in journalIn) (string, error) {
	lines := in.Lines
	if lines <= 0 {
		lines = 100
	}
	lines = min(lines, 10000)
	if in.Unit != "" && !unitName.MatchString(in.Unit) {
		return "", fmt.Errorf("%q is not a valid unit name", in.Unit)
	}
	if in.Priority != "" && !priority.MatchString(in.Priority) {
		return "", fmt.Errorf("priority %q: use emerg, alert, crit, err, warning, notice, info, debug or 0-7", in.Priority)
	}
	in.Grep = in.expression(in.Grep, false)
	if in.Grep != "" {
		if _, err := regexp.Compile(in.Grep); err != nil {
			return "", fmt.Errorf("bad grep pattern: %w", err)
		}
	}
	if !have("journalctl") {
		return r.syslog(ctx, in, lines, "/var/log/syslog", "/var/log/messages")
	}
	// Values go in --opt=value form so none can be read as another option.
	args := []string{"--no-pager", "-o", "short-iso", "-n", strconv.Itoa(lines)}
	if in.Unit != "" {
		args = append(args, "--unit="+in.Unit)
	}
	if in.Since != "" {
		args = append(args, "--since="+in.Since)
	}
	if in.Until != "" {
		args = append(args, "--until="+in.Until)
	}
	if in.Priority != "" {
		args = append(args, "--priority="+in.Priority)
	}
	if in.Grep != "" {
		args = append(args, "--grep="+in.Grep)
	}
	if in.Boot {
		args = append(args, "--boot")
	}
	if in.Kernel {
		args = append(args, "--dmesg")
	}
	res, err := run(ctx, r.journalOptions(), "journalctl", args...)
	if err != nil {
		return "", err
	}
	if res.TimedOut {
		return "", errors.New("journalctl timed out after 60s: narrow the query with unit, since or lines")
	}
	return journalEntries(res, in.Grep)
}

func journalEntries(res result, grep string) (string, error) {
	out := strings.TrimRight(res.Output, "\n")
	// Both a grep miss and a failed query can exit 1.
	trimmed := strings.TrimSpace(out)
	empty := trimmed == "" || trimmed == noJournalEntries
	if res.ExitCode != 0 && !(res.ExitCode == 1 && grep != "" && empty) {
		return "", fmt.Errorf("journalctl exited with status %d: %s", res.ExitCode, out)
	}
	if empty {
		out = noJournalEntries
	}
	return out, nil
}

// syslog is the journal fallback for hosts without journald.
func (r *registry) syslog(ctx context.Context, in journalIn, lines int, paths ...string) (string, error) {
	if strings.ContainsAny(in.Unit, "*?[") {
		return "", errors.New("unit globs require journalctl. Use a literal unit name for syslog")
	}
	var path string
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			path = p
			break
		}
	}
	if path == "" {
		return "", errors.New("no journalctl and no /var/log/syslog or /var/log/messages on this host")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", pathErr(err)
	}
	defer f.Close()
	// The last 16 MiB is plenty for any sensible number of lines.
	const window = 16 << 20
	if st, err := f.Stat(); err == nil && st.Size() > window {
		_, _ = f.Seek(st.Size()-window, io.SeekStart)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	var grep *regexp.Regexp
	if in.Grep != "" {
		grep = regexp.MustCompile(in.Grep)
	}
	var kept []string
	for _, l := range strings.Split(string(data), "\n") {
		if l == "" || (in.Unit != "" && !strings.Contains(l, strings.TrimSuffix(in.Unit, ".service"))) {
			continue
		}
		if grep != nil && !grep.MatchString(l) {
			continue
		}
		kept = append(kept, l)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	note := fmt.Sprintf("[from %s; since, until, priority, boot and kernel need journald]", path)
	return strings.Join(kept, "\n") + "\n" + note, nil
}
