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
	switch {
	case !shell && len(writers) == 0:
		b.WriteString("This server is read-only: there is no shell, and files cannot be written. ")
	case !shell:
		// --disable bash leaves the file tools: say they can change files.
		b.WriteString("There is no shell, but files can be changed with " + strings.Join(writers, " and ") + ". ")
	default:
		b.WriteString("Each bash call is a fresh non-interactive `" + strings.Join(cfg.Shell, " ") +
			"`; state like cd or exported variables does not persist between calls, so chain with && or pass cwd. " +
			"Run long or interactive commands (servers, scans, REPLs, msfconsole, ssh) with bash background: true " +
			"and drive them with job_output, job_input and job_kill. " +
			"A foreground bash call is stopped after " + FormatDuration(cfg.DefaultTimeout) + " unless its timeout says otherwise (at most " +
			FormatDuration(cfg.MaxTimeout) + "; the bash tool says how). " + jobLimitText(cfg) + " ")
	}
	b.WriteString("Use wait_for instead of sleep loops to wait for a service, port, URL, log line or job. ")
	if cfg.Audit != nil && !slices.Contains(cfg.Disabled, "audit_log") {
		b.WriteString("Every tool call is recorded; audit_log shows what earlier sessions did on this host. ")
	}
	b.WriteString("Relative paths are resolved against " + h.Home + ". " +
		"Prefer the dedicated tools (guest_health, read_file, edit_file, search_text, journal, service_status, ...) " +
		"over the shell when one fits; their output is shorter and structured.")
	if extra = strings.TrimSpace(extra); extra != "" {
		b.WriteString("\n\n" + extra)
	}
	return b.String()
}
