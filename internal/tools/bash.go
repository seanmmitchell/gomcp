package tools

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bashIn struct {
	Command             string `json:"command" jsonschema:"the shell command to run"`
	Title               string `json:"title,omitempty" jsonschema:"short human-readable purpose of the job, e.g. Build the container image. Omit commands and secrets. Reuse this title in job_output calls"`
	Timeout             int    `json:"timeout,omitempty" jsonschema:"foreground execution limit in seconds before stopping or handing off. With background: the job's time limit, -1 for none"`
	Cwd                 string `json:"cwd,omitempty" jsonschema:"working directory (default: the home directory)"`
	Background          bool   `json:"background,omitempty" jsonschema:"prefer true to start a job immediately, especially for interactive commands or uncertain runtimes; omit or use false for a quick foreground result"`
	BackgroundOnTimeout *bool  `json:"background_on_timeout,omitempty" jsonschema:"omit for automatic early handoff when available. Set explicitly to wait until the execution timeout, then stop (false) or continue as a job if allowed (true)"`
}

// bashAsRoot is isRoot, replaced in tests to cover gomcp running as root
// and as another user.
var bashAsRoot = isRoot

func (r *registry) addBash() {
	shell := strings.Join(r.cfg.Shell, " ")
	canHandoff := r.enabled("job_output", false)
	jobs := "Prefer background: true, especially for long-running or interactive commands, so the call does not block " +
		"while the job runs: you can start other jobs or tool calls in parallel and collect this one later. " +
		"The command becomes a job (in tmux when installed, so a person can watch) that " +
		"you read with job_output, type into with job_input and stop with job_kill. " + handoffHelp(r.cfg) + " " + jobLimitText(r.cfg)
	if !canHandoff {
		jobs = "Use foreground execution to receive the output. Timeout handoff requires job_output."
	}
	stop := "the command and its children are killed"
	// Unless it runs as root, the server cannot signal root processes; sudo
	// passes the SIGTERM on to its own command alone.
	rootSurvives := runtime.GOOS != "windows" && !bashAsRoot()
	if runtime.GOOS != "windows" {
		stop = fmt.Sprintf("the command's process group gets SIGTERM, then SIGKILL %s later", killGrace)
	}
	if rootSurvives {
		stop += ". Root processes get neither, except that sudo passes the SIGTERM on to the command it " +
			"started: processes that command started, and one that ignores SIGTERM, can keep running as root"
		if have("timeout") {
			stop += ", so wrap long root commands as `sudo timeout -k 5 <secs> cmd`"
		}
	}
	state := "Each call is a fresh non-interactive shell: cd and exported variables do not persist, so chain " +
		"commands with && or pass cwd. Independent commands are better run together in one call with & and wait " +
		"than as separate serial calls."
	switch {
	case r.cfg.stateful() && posixShell(r.cfg.Shell):
		state = "Each call is a non-interactive shell that starts in your session's working directory with the " +
			"variables your session exported. A foreground result with an exit code keeps shell state for the next call: cd, export, unset and " +
			"`source venv/bin/activate` carry over, like one terminal (shell variables that are not exported, " +
			"functions, aliases and shell options do not), and the result says when the session's directory " +
			"changed. cwd runs one call elsewhere without moving the session. Independent commands are better " +
			"run together in one call with & and wait than as separate serial calls."
	case r.cfg.stateful():
		state = "Each call is a fresh non-interactive shell that starts in your session's working directory; this " +
			"shell keeps no change of directory or environment between calls, so do the steps that need one in a " +
			"single call, or pass cwd."
	}
	add(r, &mcp.Tool{
		Name:  "bash",
		Title: "Run a shell command",
		Description: fmt.Sprintf("Run a shell command with `%s` and return its combined stdout and stderr, "+
			"followed by the exit code. %s stdin is empty. Use sudo for "+
			"root. At a foreground hard timeout (default %s, max %s) %s. "+
			"Long output is elided from the middle. %s Prefer the "+
			"dedicated tools (read_file, edit_file, search_text, wait_for, journal, ...) when one fits.",
			shell, state, FormatDuration(r.cfg.DefaultTimeout), FormatDuration(r.cfg.MaxTimeout), stop, jobs),
		Annotations: &mcp.ToolAnnotations{Title: "Run a shell command", DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, true, func(ctx context.Context, in bashIn) (string, error) {
		if strings.TrimSpace(in.Command) == "" {
			return "", errors.New("command is empty")
		}
		if in.Background {
			return r.startBackground(ctx, in)
		}
		timeout := timeoutFor(in.Timeout, r.cfg.DefaultTimeout, r.cfg.MaxTimeout)
		allow := r.cfg.BackgroundOnTimeout && canHandoff
		if in.BackgroundOnTimeout != nil {
			allow = *in.BackgroundOnTimeout
			if allow && !canHandoff {
				return "", errors.New("background execution needs job_output enabled")
			}
		}
		handoff := managedCommand{jobs: r.jobs, command: in.Command, title: in.Title, limit: timeout}
		if allow {
			handoff.limit = max(timeout, extendedJobLimit(timeout, r.cfg.JobMaxTimeout))
		}
		// Explicit true and false retain their original wait-until-timeout
		// semantics. An early return alone never buys more execution time.
		if in.BackgroundOnTimeout == nil && r.cfg.canYieldBash(timeout) {
			handoff.yieldAfter = r.cfg.JobHandoff
		}
		// A hard stop owns the entire group even on calls too short to
		// yield. Only a wait-until-timeout extension logs from launch.
		runner := handoff.runForeground
		if handoff.yieldAfter == 0 && handoff.limit > timeout {
			runner = handoff.run
		}
		var (
			res           result
			before, after string
			err           error
		)
		if m, ok := sessionFrom(ctx); ok {
			res, before, after, err = r.runInSession(ctx, m, in, timeout, runner)
		} else {
			args := append(append([]string{}, r.cfg.Shell[1:]...), in.Command)
			res, err = runner(ctx, runOpts{Dir: expandPath(in.Cwd), Timeout: timeout, Max: r.cfg.MaxOutput}, r.cfg.Shell[0], args...)
		}
		if err != nil {
			return "", err
		}
		if j := res.job; j != nil {
			if handoff.yieldAfter > 0 {
				msg := fmt.Sprintf("%s[still running after %s as background %s, expires at %s. Use job_output to read it or job_kill to stop it.]", before, FormatDuration(handoff.yieldAfter), j.label(), j.Deadline.Format(time.RFC3339Nano))
				// The usual head/tail clip could discard the only handle.
				if len(msg) > r.cfg.MaxOutput {
					return fmt.Sprintf("job %d", j.ID), nil
				}
				return msg, nil
			}
			return fmt.Sprintf("%s[foreground timeout %s; continuing as background %s, expires at %s. Use job_output to read it or job_kill to stop it.]", before, timeout, j.label(), j.Deadline.Format(time.RFC3339Nano)), nil
		}
		out := before + res.Output
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if after != "" {
			// What the session kept of the call (its new directory) or not.
			out += strings.TrimSuffix(after, "\n") + "\n"
		}
		if res.TimedOut {
			note := ""
			if rootSurvives {
				note = "; root processes started with sudo may still be running"
			}
			return fmt.Sprintf("%s[stopped after %s timeout%s]", out, handoff.limit, note), nil
		}
		if ctx.Err() != nil {
			// The output so far goes to the audit record as output (not in
			// the error, which --audit-output does not limit).
			return out, ctx.Err()
		}
		return fmt.Sprintf("%s[exit code %d]", out, res.ExitCode), nil
	})
}
