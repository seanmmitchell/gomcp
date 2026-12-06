package tools

import (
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
	Service  string `json:"service,omitempty" jsonschema:"systemd unit: wait until it reaches state"`
	State    string `json:"state,omitempty" jsonschema:"with service: active (default), inactive, failed, activating, ..."`
	Port     string `json:"port,omitempty" jsonschema:"TCP port (localhost) or host:port: wait until it accepts a connection"`
	Closed   bool   `json:"closed,omitempty" jsonschema:"with port: wait until it stops accepting connections instead"`
	URL      string `json:"url,omitempty" jsonschema:"http(s) URL: wait until a GET returns status"`
	Status   int    `json:"status,omitempty" jsonschema:"with url: required status code (default: any 2xx)"`
	Contains string `json:"contains,omitempty" jsonschema:"with url: the body must also contain this text"`
	Insecure bool   `json:"insecure,omitempty" jsonschema:"with url: accept any TLS certificate (self-signed lab hosts)"`
	File     string `json:"file,omitempty" jsonschema:"file path: wait until it exists, or with pattern until a new line matches"`
	Journal  string `json:"journal,omitempty" jsonschema:"systemd unit: wait until a new journal entry for it matches pattern"`
	Pattern  string `json:"pattern,omitempty" jsonschema:"regular expression for file or journal lines"`
	Existing bool   `json:"existing,omitempty" jsonschema:"with file and pattern: also match lines already in the file (default: only lines written after the wait starts)"`
	Job      int    `json:"job,omitempty" jsonschema:"background job id: wait until it ends"`
	Timeout  int    `json:"timeout,omitempty" jsonschema:"seconds to wait before giving up (default 60)"`
}

func (r *registry) addWait() {
	add(r, &mcp.Tool{
		Name:  "wait_for",
		Title: "Wait for a condition",
		Description: "Wait until one condition holds, instead of polling with sleep in bash: a systemd service " +
			"reaches a state, a TCP port opens (or closes), a URL returns the expected status (and text), a " +
			"file appears or gains a line matching pattern, the journal of a unit logs a line matching " +
			"pattern, or a background job ends. Give exactly one of service, port, url, file, journal or " +
			"job. Returns as soon as the condition holds, with how long it took; a timeout is an error that " +
			"reports the last thing seen.",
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
	timeout := 60 * time.Second
	if in.Timeout > 0 {
		timeout = min(time.Duration(in.Timeout)*time.Second, r.cfg.MaxTimeout)
	}
	pattern, err := compileOptional(in.Pattern, "pattern")
	if err != nil {
		return "", err
	}

	var (
		what  string
		check waitCheck
		every = 500 * time.Millisecond
	)
	switch {
	case in.Service != "":
		check, what, err = r.waitService(in)
	case in.Port != "":
		check, what, err = waitPort(in)
	case in.URL != "":
		check, what, err = waitURL(in)
	case in.File != "":
		check, what, err = waitFile(in, pattern)
	case in.Journal != "":
		check, what, err = r.waitJournal(in, pattern)
		every = time.Second
	case in.Job != 0:
		check, what, err = r.waitJob(in)
	}
	if err != nil {
		return "", err
	}

	start := time.Now()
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
		if err != nil {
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

func waitPort(in waitIn) (waitCheck, string, error) {
	addr := in.Port
	if _, err := strconv.Atoi(addr); err == nil {
		addr = net.JoinHostPort("127.0.0.1", addr)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, "", fmt.Errorf("port %q: give a port number or host:port", in.Port)
	}
	what := "port " + addr + " open"
	if in.Closed {
		what = "port " + addr + " closed"
	}
	return func(ctx context.Context) (bool, string, error) {
		d := net.Dialer{Timeout: 2 * time.Second}
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return in.Closed, "connect: " + err.Error(), nil
		}
		c.Close()
		return !in.Closed, "connected to " + addr, nil
	}, what, nil
}

func waitURL(in waitIn) (waitCheck, string, error) {
	if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		return nil, "", fmt.Errorf("url must start with http:// or https://")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	if in.Insecure {
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // asked for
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
		res, err := client.Do(req)
		if err != nil {
			return false, "request: " + err.Error(), nil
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
		return ok, fmt.Sprintf("status %s, %d body bytes", res.Status, len(body)), nil
	}, what, nil
}

func waitFile(in waitIn, pattern *regexp.Regexp) (waitCheck, string, error) {
	path := expandPath(in.File)
	if pattern == nil {
		return func(context.Context) (bool, string, error) {
			st, err := os.Stat(path)
			if err != nil {
				return false, "", nil
			}
			return true, fmt.Sprintf("%s exists (%s)", path, humanSize(st.Size())), nil
		}, path + " to exist", nil
	}
	// Only lines written after the wait starts count, unless Existing.
	var offset int64
	if st, err := os.Stat(path); err == nil && !in.Existing {
		offset = st.Size()
	}
	return func(context.Context) (bool, string, error) {
		data, size, _, err := readFrom(path, offset, 8<<20)
		if err != nil {
			return false, "", nil
		}
		if size < offset { // truncated or rotated: start over
			offset = 0
			return false, path + " was truncated", nil
		}
		// Only complete lines; a partial last line is read again next time.
		end := strings.LastIndexByte(string(data), '\n')
		if end < 0 {
			return false, "", nil
		}
		for _, l := range strings.Split(string(data[:end]), "\n") {
			if pattern.MatchString(l) {
				return true, "matched: " + clipLine(strings.TrimRight(l, "\r"), 300), nil
			}
		}
		offset += int64(end) + 1
		return false, "", nil
	}, fmt.Sprintf("a line matching %q in %s", in.Pattern, path), nil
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
		args := []string{"--no-pager", "-o", "short-iso", "--show-cursor", "--unit=" + in.Journal}
		if cursor != "" {
			args = append(args, "--after-cursor="+cursor)
		} else {
			args = append(args, fmt.Sprintf("--since=@%d", since.Unix()))
		}
		res, err := run(ctx, runOpts{Timeout: 15 * time.Second, Max: 4 << 20, Sudo: r.sudo()}, "journalctl", args...)
		if err != nil {
			return false, "", err
		}
		for _, l := range strings.Split(res.Output, "\n") {
			if c, ok := strings.CutPrefix(l, "-- cursor: "); ok {
				cursor = strings.TrimSpace(c)
				continue
			}
			if l != "" && pattern.MatchString(l) {
				return true, "matched: " + clipLine(l, 300), nil
			}
		}
		return false, "", nil
	}, fmt.Sprintf("a journal line from %s matching %q", in.Journal, in.Pattern), nil
}

func (r *registry) waitJob(in waitIn) (waitCheck, string, error) {
	j, err := r.jobs.load(in.Job)
	if err != nil {
		return nil, "", err
	}
	return func(ctx context.Context) (bool, string, error) {
		st := r.jobs.state(ctx, j)
		// An unknown state (tmux did not answer, a PID that cannot be
		// verified) is not an end: keep waiting, so a timeout is reported.
		return !st.Running && !st.Unknown, fmt.Sprintf("job %d %s", j.ID, st.Text), nil
	}, fmt.Sprintf("job %d to end", j.ID), nil
}
