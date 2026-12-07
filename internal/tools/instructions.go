package tools

import (
	"slices"
	"strings"
)

// Instructions is the default text that tells the model about the host,
// sent to MCP clients in the initialize response. extra, if set, is
// appended (site notes such as neighbouring services).
func Instructions(h Host, cfg Config, extra string) string {
	cfg = cfg.withDefaults()
	var b strings.Builder
	b.WriteString("Tools that run on " + h.Summary() + ". ")
	shell := !cfg.ReadOnly && !slices.Contains(cfg.Disabled, "bash")
	var writers []string
	for _, t := range []string{"write_file", "edit_file"} {
		if !cfg.ReadOnly && !slices.Contains(cfg.Disabled, t) {
			writers = append(writers, t)
		}
	}
	if cfg.stateful() {
		b.WriteString("This server keeps sessions: call session_start first, with a topic, then pass the id it " +
			"returns as session to every tool except session_start, session_list and guest_health. A session groups your calls " +
			"for one task; start one per task, and one per parallel line of work or subagent. ")
		if shell {
			b.WriteString("It has its own workspace directory, where its bash calls start. ")
		}
	}
	jobs := "Run long or interactive commands (servers, scans, REPLs, msfconsole, ssh) with bash background: true " +
		"and drive them with job_output, job_input and job_kill. " +
		"A foreground bash call is stopped after " + FormatDuration(cfg.DefaultTimeout) + " unless its timeout says otherwise (at most " +
		FormatDuration(cfg.MaxTimeout) + "; the bash tool says how). " + jobLimitText(cfg) + " "
	switch {
	case cfg.stateful() && shell && posixShell(cfg.Shell):
		b.WriteString("Each bash call runs `" + strings.Join(cfg.Shell, " ") + "` in the session's working directory with " +
			"the variables it exported: cd, export and unset carry over to the session's next calls, like one terminal " +
			"(shell variables that are not exported, functions, aliases and shell options do not). " + jobs +
			"Close a session with session_close when its task is done. ")
	case !shell && len(writers) == 0:
		b.WriteString("This server is read-only: there is no shell, and files cannot be written. ")
	case !shell:
		// --disable bash leaves the file tools: say they can change files.
		b.WriteString("There is no shell, but files can be changed with " + strings.Join(writers, " and ") + ". ")
	case cfg.stateful():
		b.WriteString("Each bash call is a fresh non-interactive `" + strings.Join(cfg.Shell, " ") +
			"` that starts in the session's working directory; a change of directory or environment does not persist " +
			"between calls, so do the steps that need one in a single call, or pass cwd. " + jobs +
			"Close a session with session_close when its task is done. ")
	default:
		b.WriteString("Each bash call is a fresh non-interactive `" + strings.Join(cfg.Shell, " ") +
			"`; state like cd or exported variables does not persist between calls, so chain with && or pass cwd. " + jobs)
	}
	b.WriteString("Use wait_for instead of sleep loops to wait for a service, port, URL, log line or job. ")
	if cfg.Audit != nil && !slices.Contains(cfg.Disabled, "audit_log") {
		b.WriteString("Every tool call is recorded. After a server restart, use session_list in stateful mode and audit_log to find the original call and its result before submitting work again. ")
	}
	if cfg.stateful() && shell {
		b.WriteString("Relative paths are resolved against the session's working directory (~ is " + h.Home + "); " +
			"prefer absolute paths when it matters where a command runs. ")
	} else {
		b.WriteString("Relative paths are resolved against " + h.Home + ". ")
	}
	b.WriteString("Prefer the dedicated tools (guest_health, read_file, edit_file, search_text, journal, service_status, ...) " +
		"over the shell when one fits; their output is shorter and structured.")
	if extra = strings.TrimSpace(extra); extra != "" {
		b.WriteString("\n\n" + extra)
	}
	return b.String()
}
