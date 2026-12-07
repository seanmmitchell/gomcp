package tools

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bashIn struct {
	Command    string `json:"command" jsonschema:"the shell command to run"`
	Timeout    int    `json:"timeout,omitempty" jsonschema:"seconds before the command is stopped. With background: the job's time limit, -1 for none"`
	Cwd        string `json:"cwd,omitempty" jsonschema:"working directory (default: the server user's home)"`
	Durable    bool   `json:"durable,omitempty" jsonschema:"start a named batch job that survives server restarts. command is the name of an executable in the configured durable jobs directory"`
	Background bool   `json:"background,omitempty" jsonschema:"start the command as a background job and return its id at once: for long-running or interactive commands (servers, scans, REPLs, msfconsole, ssh)"`
}

// bashAsRoot is isRoot, replaced in tests to cover gomcp running as root
// and as another user.
var bashAsRoot = isRoot

func (r *registry) addBash() {
	shell := strings.Join(r.cfg.Shell, " ")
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
	add(r, &mcp.Tool{
		Name:  "bash",
		Title: "Run a shell command",
		Description: fmt.Sprintf("Run a shell command with `%s` and return its combined stdout and stderr, "+
			"followed by the exit code. Each call is a fresh non-interactive shell: cd and exported "+
			"variables do not persist, so chain commands with && or pass cwd. stdin is empty. Use sudo for "+
			"root. After timeout seconds (default %s, max %s) %s. "+
			"Long output is elided from the middle. For anything long-running or interactive set "+
			"background: the command becomes a job (in tmux when installed, so a person can watch) that "+
			"you read with job_output, type into with job_input and stop with job_kill. %s Prefer the "+
			"dedicated tools (read_file, edit_file, search_text, wait_for, journal, ...) when one fits.",
			shell, FormatDuration(r.cfg.DefaultTimeout), FormatDuration(r.cfg.MaxTimeout), stop, jobLimitText(r.cfg)),
		Annotations: &mcp.ToolAnnotations{Title: "Run a shell command", DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, true, func(ctx context.Context, in bashIn) (string, error) {
		if strings.TrimSpace(in.Command) == "" {
			return "", errors.New("command is empty")
		}
		if in.Background || in.Durable {
			return r.startBackground(ctx, in)
		}
		timeout := timeoutFor(in.Timeout, r.cfg.DefaultTimeout, r.cfg.MaxTimeout)
		args := append(append([]string{}, r.cfg.Shell[1:]...), in.Command)
		res, err := run(ctx, runOpts{Dir: expandPath(in.Cwd), Timeout: timeout, Max: r.cfg.MaxOutput}, r.cfg.Shell[0], args...)
		if err != nil {
			return "", err
		}
		out := res.Output
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if res.TimedOut {
			note := ""
			if rootSurvives {
				note = "; root processes started with sudo may still be running"
			}
			return fmt.Sprintf("%s[stopped after %s timeout%s]", out, timeout, note), nil
		}
		if ctx.Err() != nil {
			// The output so far goes to the audit record as output (not in
			// the error, which --audit-output does not limit).
			return out, ctx.Err()
		}
		return fmt.Sprintf("%s[exit code %d]", out, res.ExitCode), nil
	})
}
