package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type waitIn struct {
	toolJobOptions
	patternOptions
	Service  string `json:"service,omitempty" jsonschema:"systemd unit: wait until it reaches state"`
	State    string `json:"state,omitempty" jsonschema:"with service: active (default), inactive, failed, activating, ..."`
	Port     string `json:"port,omitempty" jsonschema:"TCP port (localhost) or host:port: wait until it accepts a connection"`
	Closed   bool   `json:"closed,omitempty" jsonschema:"with port: wait until it stops accepting connections instead"`
	URL      string `json:"url,omitempty" jsonschema:"http(s) URL: wait until a GET returns status"`
	Status   int    `json:"status,omitempty" jsonschema:"with url: required status code (default: any 2xx)"`
	Contains string `json:"contains,omitempty" jsonschema:"with url: the first 1 MiB of the response body must contain this text"`
	Insecure bool   `json:"insecure,omitempty" jsonschema:"with url: accept any TLS certificate (self-signed lab hosts)"`
	File     string `json:"file,omitempty" jsonschema:"file path: wait until it exists, or with pattern until a new line matches"`
	Journal  string `json:"journal,omitempty" jsonschema:"systemd unit: wait until a new journal entry for it matches pattern"`
	Pattern  string `json:"pattern,omitempty" jsonschema:"regular expression for a line in a file, the journal or job output"`
	Existing bool   `json:"existing,omitempty" jsonschema:"with file or job and pattern: also match lines already present (default: only lines written after the wait starts)"`
	Job      int    `json:"job,omitempty" jsonschema:"background job id: wait until it ends, or until its output matches pattern (requires job_output)"`
}

func (r *registry) addWait() {
	// An invalid mode or targets make every port and url wait fail
	// (gomcp serve and tools reject it at startup with CheckWaitRules).
	reach, open := "", false
	if pol, err := newNetPolicy(r.cfg.WaitMode, r.cfg.WaitTargets); err == nil {
		reach, open = " "+pol.reach(), pol.openWorld()
	}
	const title = "Wait for a condition"
	addJobTool(r, &mcp.Tool{
		Name:  "wait_for",
		Title: title,
		Description: "Wait until one condition holds, instead of polling with sleep in bash: a systemd service " +
			"reaches a state, a TCP port opens (or closes), a URL returns the expected status (and text), a " +
			"file appears or gains a line matching pattern, the journal of a unit logs a line matching " +
			"pattern, or a background job ends or prints a line matching pattern. A job pattern watches new lines. " +
			"Set existing: true for a marker the job may already have printed, including output returned at launch. " +
			"Give exactly one of service, port, url, file, journal or " +
			"job. Returns as soon as the condition holds, with how long it took; a timeout is an error that " +
			"reports the last thing seen. Timeout " + FormatDuration(r.cfg.WaitTimeout) + " by default, at most " +
			FormatDuration(r.cfg.WaitMaxTimeout) + "." + reach,
		// port and url are network clients: open world when the operator
		// lets them reach more than this host.
		Annotations: &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: ptr(open)},
	}, false, r.waitFor)
}

// waitCheck reports whether the condition holds and what it saw.
type waitCheck func(ctx context.Context) (bool, string, error)

func (r *registry) waitFor(ctx context.Context, in waitIn) (string, error) {
	set := 0
	for _, s := range []bool{in.Service != "", in.Port != "", in.URL != "", in.File != "", in.Journal != "", in.Job != 0} {
		if s {
			set++
		}
	}
	if set != 1 {
		return "", errors.New("give exactly one of service, port, url, file, journal or job")
	}
	timeout := timeoutFor(in.Timeout, r.cfg.WaitTimeout, r.cfg.WaitMaxTimeout)
	pattern, err := compileOptional(in.expression(in.Pattern, false), "pattern")
	if err != nil {
		return "", err
	}

	var (
		what  string
		check waitCheck
		every = 500 * time.Millisecond
	)
	var pol *netPolicy
	if in.Port != "" || in.URL != "" {
		if pol, err = newNetPolicy(r.cfg.WaitMode, r.cfg.WaitTargets); err != nil {
			return "", err
		}
	}
	switch {
	case in.Service != "":
		check, what, err = r.waitService(in)
	case in.Port != "":
		check, what, err = waitPort(in, pol)
	case in.URL != "":
		check, what, err = waitURL(in, pol)
	case in.File != "":
		in.File = expandPathIn(r.dir(ctx), in.File) // relative to the session's directory
		check, what, err = waitFile(in, pattern, r.private())
	case in.Journal != "":
		check, what, err = r.waitJournal(in, pattern)
		every = time.Second
	case in.Job != 0:
		check, what, err = r.waitJob(in, pattern)
	}
	if err != nil {
		return "", err
	}

	start := time.Now()
	if ready, _ := ctx.Value(toolJobContextKey{}).(string); ready != "" {
		if err := os.WriteFile(ready, nil, 0600); err != nil {
			return "", fmt.Errorf("acknowledging wait startup: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for attempt := 1; ; attempt++ {
		ok, seen, err := check(ctx)
		if err != nil {
			return "", err
		}
		// A check cut short by the end of the wait saw nothing of the
		// target (a request "context deadline exceeded"): keep what the
		// last full check saw.
		if seen != "" && (ok || ctx.Err() == nil) {
			last = seen
		}
		if ok {
			msg := fmt.Sprintf("%s: yes, after %s (%d checks)", what, time.Since(start).Round(100*time.Millisecond), attempt)
			if last != "" {
				msg += "\n" + last
			}
			return msg, nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", fmt.Errorf("timed out after %s waiting for %s; last seen: %s", timeout, what, orNothing(last))
			}
			return "", ctx.Err()
		case <-time.After(every):
		}
	}
}

func orNothing(s string) string {
	if s == "" {
		return "nothing"
	}
	return s
}

func (r *registry) waitService(in waitIn) (waitCheck, string, error) {
	if !unitName.MatchString(in.Service) {
		return nil, "", fmt.Errorf("%q is not a valid unit name", in.Service)
	}
	if !have("systemctl") {
		return nil, "", errors.New("waiting for a service needs systemd (systemctl)")
	}
	want := in.State
	if want == "" {
		want = "active"
	}
	if !regexp.MustCompile(`^[a-z-]+$`).MatchString(want) {
		return nil, "", fmt.Errorf("state %q is not a unit state such as active or failed", want)
	}
	return func(ctx context.Context) (bool, string, error) {
		res, err := run(ctx, runOpts{Timeout: 10 * time.Second}, "systemctl", "show", "--no-pager", "-p", "ActiveState,SubState,LoadState", "--", in.Service)
		if done, err := helperFailed(ctx, res, err, "systemctl"); done {
			return false, "", err
		}
		kv := map[string]string{}
		for _, l := range strings.Split(res.Output, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
				kv[k] = v
			}
		}
		if kv["LoadState"] == "not-found" {
			// A transient or removed unit is unloaded once it stops.
			if want == "inactive" {
				return true, in.Service + " is not loaded (inactive)", nil
			}
			return false, "", fmt.Errorf("unit %s not found", in.Service)
		}
		seen := fmt.Sprintf("%s is %s (%s)", in.Service, kv["ActiveState"], kv["SubState"])
		return kv["ActiveState"] == want, seen, nil
	}, fmt.Sprintf("service %s %s", in.Service, want), nil
}

// helperFailed sorts out a failed systemctl or journalctl check. A helper
// that cannot run or exits non-zero is an error: it will not work on the
// next try either (no systemd, sudo needs a password), and its message
// says why. A timeout is not: the check is simply repeated, unless the
// wait itself is over. done reports that the check must stop here.
func helperFailed(ctx context.Context, res result, err error, name string) (done bool, _ error) {
	switch {
	case err != nil:
		return true, err
	case res.TimedOut:
		return true, nil // seen nothing; ctx decides whether to go on
	case res.ExitCode != 0:
		return true, fmt.Errorf("%s exited with status %d: %s", name, res.ExitCode, clip(strings.TrimSpace(res.Output), 2000))
	}
	return ctx.Err() != nil, nil
}

// waitPort connects to in.Port through pol.
func waitPort(in waitIn, pol *netPolicy) (waitCheck, string, error) {
	addr := in.Port
	if _, err := strconv.Atoi(addr); err == nil {
		addr = net.JoinHostPort("127.0.0.1", addr)
	}
	if h, p, err := net.SplitHostPort(addr); err == nil && h == "" {
		// ":8080", as servers log it, is this host (as for net.Dial).
		addr = net.JoinHostPort("127.0.0.1", p)
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", fmt.Errorf("port %q: give a port number or host:port", in.Port)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, "", fmt.Errorf("port %q: the port must be a number from 1 to 65535", in.Port)
	}
	what := "port " + addr + " open"
	if in.Closed {
		what = "port " + addr + " closed"
	}
	return func(ctx context.Context) (bool, string, error) {
		c, err := pol.dial(ctx, "tcp", addr, 2*time.Second)
		if err != nil {
			if b := asBlocked(err); b != nil {
				return false, "", b
			}
			if ctx.Err() != nil {
				return false, "", nil
			}
			// Only a refused connection shows the port is closed. A DNS
			// failure, an unreachable host or a dial timeout says nothing
			// about the port: keep waiting, and report it if time runs out.
			return in.Closed && connRefused(err), "connect: " + netFailure(err, "connect failed"), nil
		}
		c.Close()
		return !in.Closed, "connected to " + addr, nil
	}, what, nil
}

// waitURL sends GET requests to in.URL through pol.
func waitURL(in waitIn, pol *netPolicy) (waitCheck, string, error) {
	if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		return nil, "", fmt.Errorf("url must start with http:// or https://")
	}
	// A transport of its own. Every connection, redirects included, goes
	// through the policy. No proxy: it would hide the real destination. No
	// keep-alive: this wait is its only user, so no idle connection may
	// outlive the call.
	t := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return pol.dial(ctx, network, addr, 10*time.Second)
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
	}
	if in.Insecure {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // asked for
	}
	redirected := false // by the request in progress (checks run one at a time)
	client := &http.Client{
		Transport: t,
		Timeout:   10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			switch {
			case in.Status >= 300 && in.Status < 400:
				// A redirect status can only be seen if it is not followed.
				return http.ErrUseLastResponse
			case len(via) >= 10:
				return errTooManyRedirects
			case req.URL.Scheme != "http" && req.URL.Scheme != "https":
				return errRedirectScheme
			}
			redirected = true
			return nil
		},
	}
	what := in.URL + " returning 2xx"
	if in.Status != 0 {
		what = fmt.Sprintf("%s returning %d", in.URL, in.Status)
	}
	if in.Contains != "" {
		what += fmt.Sprintf(" containing %q", in.Contains)
	}
	return func(ctx context.Context) (bool, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
		if err != nil {
			return false, "", err
		}
		redirected = false
		res, err := client.Do(req)
		if err != nil {
			if b := asBlocked(err); b != nil {
				if redirected {
					// The server chose the destination: not named.
					return false, "", &blockedError{redirect: true, mode: pol.mode}
				}
				return false, "", b
			}
			if ctx.Err() != nil {
				return false, "", nil // cut off by the wait's end: keep what was last seen
			}
			// Not err.Error(): it can quote the response (see netFailure).
			return false, "request: " + netFailure(err, "not a valid HTTP response"), nil
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		ok := res.StatusCode >= 200 && res.StatusCode < 300
		if in.Status != 0 {
			ok = res.StatusCode == in.Status
		}
		if ok && in.Contains != "" {
			ok = strings.Contains(string(body), in.Contains)
		}
		// The standard text for the code, not the reason phrase the server sent.
		status := strconv.Itoa(res.StatusCode)
		if text := http.StatusText(res.StatusCode); text != "" {
			status += " " + text
		}
		return ok, fmt.Sprintf("status %s, %d body bytes", status, len(body)), nil
	}, what, nil
}

// waitFile waits for in.File. It keeps out of private and, on Windows, off
// network and device paths, checked again before each look: a symlink or
// junction along the path may change during the wait. A file it reads is
// checked once open too (see privateState.checkOpen).
func waitFile(in waitIn, pattern *regexp.Regexp, private privateState) (waitCheck, string, error) {
	path, err := filePath(in.File) // no network or device paths on Windows
	if err != nil {
		return nil, "", err
	}
	if err := private.check(path); err != nil {
		return nil, "", err
	}
	if pattern == nil {
		return func(context.Context) (bool, string, error) {
			if err := checkLocalPath(path); err != nil {
				return false, "", err
			}
			if err := private.check(path); err != nil {
				return false, "", err
			}
			st, err := os.Stat(path)
			if errors.Is(err, os.ErrPermission) {
				return false, "", pathErr(err)
			}
			if err != nil {
				return false, "", nil
			}
			return true, fmt.Sprintf("%s exists (%s)", path, humanSize(st.Size())), nil
		}, path + " to exist", nil
	}
	st, err := os.Stat(path)
	if err == nil && !st.Mode().IsRegular() {
		// Opening a named pipe blocks until a writer comes, past any timeout.
		return nil, "", fmt.Errorf("%s is a %s, not a regular file", path, fileType(st.Mode()))
	}
	t := &fileTail{path: path, pattern: pattern, private: private}
	// Only lines written after the wait starts count, unless Existing.
	if !in.Existing && err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", pathErr(err)
	}
	if !in.Existing && err == nil {
		t.offset, t.id = st.Size(), st
		f, st, err := t.open()
		if err != nil {
			return nil, "", err
		}
		if f != nil {
			t.offset, t.id = st.Size(), st
			t.mark = markAt(f, t.offset)
			f.Close()
		}
		// A writer can deny opening a file even when its size is known.
		// Never match a suffix without knowing where the last line started.
		if t.offset > 0 {
			if len(t.mark) == 0 {
				return nil, "", fmt.Errorf("cannot read the end of %s to start the wait", path)
			}
			t.midLine = t.mark[len(t.mark)-1] != '\n'
		}
	}
	return t.check, fmt.Sprintf("a line matching %s in %s", displayPattern(pattern.String()), path), nil
}

// fileTail follows a growing file for waitFile, line by line.
type fileTail struct {
	path    string
	pattern *regexp.Regexp
	private privateState
	offset  int64       // the next byte to read, at the start of a line unless midLine
	midLine bool        // offset is inside a line whose start was skipped
	id      os.FileInfo // the file offset belongs to, to notice rotation
	mark    []byte      // the bytes just before offset, to notice a rewrite
	partial string      // the unterminated last line seen by the previous check
	partAt  int64       // where partial starts
}

// tailRead is how much of new output one check reads; with more, the
// oldest part is skipped.
const tailRead = 8 << 20

// open opens the file for a look, once it is seen to be a regular file
// (opening a named pipe blocks until a writer comes), and refuses it if it
// is gomcp's private state. It returns no file and no error while there is
// none to read; the stat is of the open file.
func (t *fileTail) open() (*os.File, os.FileInfo, error) {
	st, err := os.Stat(t.path)
	if errors.Is(err, os.ErrPermission) {
		return nil, nil, pathErr(err)
	}
	if err != nil {
		return nil, nil, nil
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is now a %s, not a regular file", t.path, fileType(st.Mode()))
	}
	f, st, err := openRegular(t.path, os.O_RDONLY, 0)
	switch {
	case errors.Is(err, os.ErrPermission) || (err != nil && st != nil):
		return nil, nil, err // unreadable or no longer a regular file
	case err != nil:
		return nil, nil, nil
	}
	if err := t.private.checkOpen(f); err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// markAt returns the (up to) 64 bytes of f before off.
func markAt(f *os.File, off int64) []byte {
	n := min(off, 64)
	if n == 0 {
		return nil
	}
	b := make([]byte, n)
	if k, err := f.ReadAt(b, off-n); err != nil || int64(k) != n {
		return nil
	}
	return b
}

// restart starts over at the beginning of a new or rewritten file.
func (t *fileTail) restart(st os.FileInfo) {
	t.offset, t.midLine, t.id, t.mark, t.partial, t.partAt = 0, false, st, nil, "", 0
}

func (t *fileTail) check(context.Context) (bool, string, error) {
	if err := checkLocalPath(t.path); err != nil {
		return false, "", err
	}
	if err := t.private.check(t.path); err != nil {
		return false, "", err
	}
	f, st, err := t.open()
	if f == nil {
		return false, "", err
	}
	defer f.Close()
	switch {
	case t.id != nil && !os.SameFile(t.id, st): // rotated: a new file
		t.restart(st)
		return false, t.path + " was replaced; reading the new file", nil
	case st.Size() < t.offset: // truncated
		t.restart(st)
		return false, t.path + " was truncated", nil
	case t.mark != nil && !bytes.Equal(markAt(f, t.offset), t.mark):
		// Truncated and written again past the old offset before this check.
		t.restart(st)
		return false, t.path + " was rewritten", nil
	}
	t.id = st

	data, _, skipped, err := readOpen(f, t.offset, tailRead)
	if err != nil {
		return false, "", nil
	}
	base := t.offset + skipped
	if skipped > 0 {
		t.midLine = true // the data starts inside a line
	}
	if t.midLine {
		// Drop the rest of a line whose start was not read: matching a
		// fragment could match a pattern the whole line does not.
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			t.offset, t.partial = base+int64(len(data)), ""
			t.mark = markAt(f, t.offset)
			return false, "", nil
		}
		data, base, t.midLine = data[i+1:], base+int64(i)+1, false
	}

	// Complete lines are matched once; the offset then moves past them.
	end := bytes.LastIndexByte(data, '\n')
	if end >= 0 {
		for l := range strings.SplitAfterSeq(string(data[:end+1]), "\n") {
			if l != "" && matchesLine(t.pattern, l) {
				return true, "matched: " + clipLine(strings.TrimRight(l, "\r\n"), 300), nil
			}
		}
	}
	t.offset = base + int64(end) + 1
	t.mark = markAt(f, t.offset)

	// An unterminated last line may still grow, so it is read again next
	// time. It is matched once it has stayed the same for a whole interval
	// (a file whose last line has no newline, printf "ready").
	last := strings.TrimSuffix(string(data[end+1:]), "\r")
	stable := last != "" && last == t.partial && t.offset == t.partAt
	t.partial, t.partAt = last, t.offset
	if stable && t.pattern.MatchString(last) {
		return true, "matched: " + clipLine(last, 300), nil
	}
	return false, "", nil
}

func (r *registry) waitJournal(in waitIn, pattern *regexp.Regexp) (waitCheck, string, error) {
	if pattern == nil {
		return nil, "", errors.New("journal needs pattern")
	}
	if !unitName.MatchString(in.Journal) {
		return nil, "", fmt.Errorf("%q is not a valid unit name", in.Journal)
	}
	if !have("journalctl") {
		return nil, "", errors.New("waiting on the journal needs journald (journalctl); use file with /var/log/... instead")
	}
	since := time.Now().Add(-time.Second)
	cursor := ""
	return func(ctx context.Context) (bool, string, error) {
		// -o cat prints the message alone, so the pattern sees what the
		// unit logged (^ anchors at its start), not a timestamp and host.
		args := []string{"--no-pager", "-o", "cat", "--show-cursor", "--unit=" + in.Journal}
		if cursor != "" {
			args = append(args, "--after-cursor="+cursor)
		} else {
			args = append(args, fmt.Sprintf("--since=@%d", since.Unix()))
		}
		res, err := run(ctx, runOpts{Timeout: 15 * time.Second, Max: 4 << 20, Sudo: r.sudo()}, "journalctl", args...)
		if done, err := helperFailed(ctx, res, err, "journalctl"); done {
			return false, "", err
		}
		for l := range strings.SplitAfterSeq(res.Output, "\n") {
			if c, ok := strings.CutPrefix(l, "-- cursor: "); ok {
				cursor = strings.TrimSpace(c)
				continue
			}
			if l != "" && matchesLine(pattern, l) {
				return true, "matched: " + clipLine(strings.TrimRight(l, "\r\n"), 300), nil
			}
		}
		return false, "", nil
	}, fmt.Sprintf("a journal line from %s matching %s", in.Journal, displayPattern(pattern.String())), nil
}

func (r *registry) waitJob(in waitIn, pattern *regexp.Regexp) (waitCheck, string, error) {
	if pattern != nil && !r.enabled("job_output", false) {
		return nil, "", errors.New("a job output pattern requires job_output to be enabled on this server")
	}
	j, err := r.jobs.load(in.Job)
	if err != nil {
		return nil, "", err
	}
	if pattern != nil {
		return r.jobs.waitForPattern(j, pattern, in.Existing)
	}
	return func(ctx context.Context) (bool, string, error) {
		st := r.jobs.state(ctx, j)
		// An unknown state (tmux did not answer, a PID that cannot be
		// verified) is not an end: keep waiting, so a timeout is reported.
		return !st.Running && !st.Unknown, fmt.Sprintf("job %d %s", j.ID, st.Text), nil
	}, fmt.Sprintf("job %d to end", j.ID), nil
}
