package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Embedded only in the ordinary read tools that can run independently.
type toolJobOptions struct {
	Title               string `json:"title,omitempty" jsonschema:"short human-readable purpose of the job. Omit commands and secrets. Reuse this title in job_output calls"`
	Background          bool   `json:"background,omitempty" jsonschema:"return a job ID immediately; job_output shows the tool's result"`
	BackgroundOnTimeout *bool  `json:"background_on_timeout,omitempty" jsonschema:"continue as a job at the foreground timeout; requires job_output"`
	Timeout             int    `json:"timeout,omitempty" jsonschema:"time limit in seconds; for wait_for see the condition timeout in its description"`
}

func (o toolJobOptions) jobOptions() toolJobOptions { return o }

// The parent already admitted and audited the request. Only addJobTool
// registers handlers in the child, using the same policy and typed handler
// as an inline call. Arguments and paths travel over stdin, never a shell.
type toolJobRequest struct {
	Config  Config
	Tool    string
	Args    json.RawMessage
	Session sessionMeta
	Ready   string // acknowledgement after wait_for has initialized its cursor
}

func (r toolJobRequest) input(ready string) (io.Reader, error) {
	r.Ready = ready
	payload, err := json.Marshal(r)
	return bytes.NewReader(payload), err
}

// dedicatedJobs is appended to every dedicated tool that can run as a job. It
// leads with parallel use because that, not duration, is what most often
// decides between a foreground call and a job.
const dedicatedJobs = "Foreground returns the result inline: keep independent calls independent and issue them in parallel, " +
	"since each tool call waits for its own result. For a long or uncertain operation, or one that should run alongside " +
	"other work, set background: true and read the result with job_output instead of blocking. " +
	"Set background_on_timeout to hand off at the foreground timeout."

func addJobTool[In interface{ jobOptions() toolJobOptions }](r *registry, tool *mcp.Tool, mutating bool, fn func(context.Context, In) (string, error)) {
	if r.jobHandlers != nil {
		if r.enabled(tool.Name, mutating) {
			r.jobHandlers[tool.Name] = func(ctx context.Context, args json.RawMessage) (string, error) {
				var in In
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return fn(ctx, in)
			}
		}
		return
	}
	canStart := r.enabled("job_output", false)
	if canStart {
		tool.Description += " " + dedicatedJobs
	}
	add(r, tool, mutating, func(ctx context.Context, in In) (string, error) {
		opts := in.jobOptions()
		auto := r.cfg.BackgroundOnTimeout && canStart
		if opts.BackgroundOnTimeout != nil {
			auto = *opts.BackgroundOnTimeout
		}
		if (opts.Background || auto) && !canStart {
			return "", errors.New("background execution needs the job tools enabled")
		}
		// A wait has its own condition timeout and cap. Other tools keep
		// their ordinary inline behaviour unless a deadline is requested.
		wait, isWait := any(&in).(*waitIn)
		timeout := timeoutFor(opts.Timeout, r.cfg.DefaultTimeout, r.cfg.MaxTimeout)
		cap := r.cfg.JobMaxTimeout
		if isWait {
			timeout = timeoutFor(opts.Timeout, r.cfg.WaitTimeout, r.cfg.WaitMaxTimeout)
			if cap <= 0 || r.cfg.WaitMaxTimeout < cap {
				cap = r.cfg.WaitMaxTimeout
			}
		}
		limit := extendedJobLimit(timeout, cap)
		transfer := auto && limit > timeout
		if !opts.Background && !transfer {
			if !isWait && (opts.Timeout > 0 || auto) {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			out, err := fn(ctx, in)
			if err == nil {
				err = ctx.Err()
			}
			return out, err
		}
		cfg := r.cfg
		// These stores belong to the server even when the worker starts in
		// a different session directory.
		cfg.DataDir = filepath.Dir(r.jobs.dir)
		cfg.WorkspaceDir = r.sessions.workspace
		if opts.Background {
			limit, _ = r.jobLimit(opts.Timeout)
		} else if isWait {
			// One sequence of checks spans the handoff, including file and
			// journal positions. The condition still obeys --wait-max-timeout.
			cfg.WaitTimeout = limit
			wait.Timeout = 0
		}
		args, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		session, _ := sessionFrom(ctx)
		request := toolJobRequest{Config: cfg, Tool: tool.Name, Args: args, Session: session}
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		command := managedCommand{jobs: r.jobs, command: tool.Name, title: opts.Title, limit: limit, background: opts.Background, input: request.input}
		command.waitCursor = isWait && wait.Pattern != "" && (!wait.Existing || wait.Journal != "")
		res, err := command.run(ctx, runOpts{Dir: expandPath(r.dir(ctx)), Timeout: timeout, Max: cfg.MaxOutput}, exe, "tool-job")
		if err != nil {
			return "", err
		}
		if j := res.job; j != nil {
			expiry := "no time limit"
			if j.Deadline != nil {
				expiry = "expires at " + j.Deadline.Format(time.RFC3339)
			}
			return fmt.Sprintf("%s is background %s (%s). Use job_output to read its result.", tool.Name, j.label(), expiry), nil
		}
		if err := ctx.Err(); err != nil {
			return res.Output, err
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("%s exited %d: %s", tool.Name, res.ExitCode, strings.TrimSpace(res.Output))
		}
		return res.Output, nil
	})
}

// RunToolJob is the private tool-job subprocess entry point. It uses the
// configured native tool implementation exactly once, including validation,
// private path checks, output limits and the session's working directory.
func RunToolJob(ctx context.Context, input io.Reader, output io.Writer) error {
	var request toolJobRequest
	if err := json.NewDecoder(input).Decode(&request); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, toolJobContextKey{}, request.Ready)
	r := newRegistry(nil, request.Config)
	r.jobHandlers = make(map[string]func(context.Context, json.RawMessage) (string, error))
	r.addAll()
	fn := r.jobHandlers[request.Tool]
	if fn == nil {
		return fmt.Errorf("tool %q is unavailable as a background job", request.Tool)
	}
	if request.Session.ID != "" {
		ctx = context.WithValue(ctx, sessionKey{}, sessionUse{meta: request.Session})
	}
	out, err := fn(ctx, request.Args)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = io.WriteString(output, clip(out, r.cfg.MaxOutput))
	return err
}

// A native job owns a process group. The value is the optional path where
// a pattern wait acknowledges its starting position to the parent.
type toolJobContextKey struct{}
