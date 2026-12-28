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
	jobs := "Prefer bash background: true when running commands, especially if the runtime is uncertain or the command is interactive, " +
		"so the call does not block: the job then proceeds while you do other work, including other tool calls in parallel. " +
		"Use foreground for quick results. Follow jobs with job_output, job_input and job_kill. " +
		"Give background jobs a short title describing their purpose and include it with the id on every job_output call. " +
		"The foreground timeout defaults to " + FormatDuration(cfg.DefaultTimeout) + " (at most " +
		FormatDuration(cfg.MaxTimeout) + "). " + handoffHelp(cfg) + " " + jobLimitText(cfg) + " "
	if slices.Contains(cfg.Disabled, "job_output") {
		jobs = "Use foreground calls to receive command output. Timeout handoff requires job_output. "
	}
	switch {
	case cfg.stateful() && shell && posixShell(cfg.Shell):
		b.WriteString("Each bash call runs `" + strings.Join(cfg.Shell, " ") + "` in the session's working directory with " +
			"the variables it exported: foreground calls that finish inline carry cd, export and unset over to the session's next calls, like one terminal " +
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
	b.WriteString("Use wait_for instead of sleep loops to wait for a service, port, URL, log line or job. A wait_for timeout leaves the job running; follow its existing ID. ")
	if !cfg.ReadOnly && !slices.Contains(cfg.Disabled, "bash") && !slices.Contains(cfg.Disabled, "job_output") {
		b.WriteString("For long searches, waits and host queries, use background: true on the dedicated tool itself, then read its result with job_output. ")
	}
	// Parallel use is the single biggest lever on wall-clock time, so it is
	// stated as a rule of its own rather than implied by the job advice.
	b.WriteString("Work in parallel where the work allows it. Each call waits for its own result, so independent calls " +
		"(several reads, searches or host queries; unrelated commands) should be issued together rather than one after " +
		"another, and one bash call should hold independent commands joined with & and wait rather than serial &&. " +
		"If a step is long or its runtime uncertain, send it as a background job and let the wait for the next step " +
		"cover it instead of idling; collect it with job_output when you need it. ")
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
