package tools

import (
	"context"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestTimeoutFor(t *testing.T) {
	for _, c := range []struct {
		sec       int
		def, max  time.Duration
		want      time.Duration
		situation string
	}{
		{0, time.Minute, time.Hour, time.Minute, "default"},
		{-5, time.Minute, time.Hour, time.Minute, "negative is the default"},
		{30, time.Minute, time.Hour, 30 * time.Second, "asked for"},
		{7200, time.Minute, time.Hour, time.Hour, "capped"},
		{0, time.Minute, 10 * time.Second, 10 * time.Second, "default capped by max"},
		{min(10_000_000_000, math.MaxInt), time.Minute, time.Hour, time.Hour, "huge: no overflow"},
		{int(^uint(0) >> 1), time.Minute, time.Hour, time.Hour, "max int"},
	} {
		if got := timeoutFor(c.sec, c.def, c.max); got != c.want {
			t.Errorf("%s: timeoutFor(%d, %s, %s) = %s, want %s", c.situation, c.sec, c.def, c.max, got, c.want)
		}
	}
}

func TestWaitForTimeouts(t *testing.T) {
	cs := connect(t, Config{WaitMaxTimeout: time.Second})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// The 60s default is capped by WaitMaxTimeout; a huge timeout does not wrap.
	start := time.Now()
	fails(t, cs, "wait_for", map[string]any{"port": ln.Addr().String(), "closed": true}, "timed out after 1s")
	fails(t, cs, "wait_for", map[string]any{"port": ln.Addr().String(), "closed": true, "timeout": min(10_000_000_000, math.MaxInt)}, "timed out after 1s")
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("two capped waits took %s", d)
	}
}

func TestWaitPortClosed(t *testing.T) {
	cs := connect(t, Config{})
	// Bad ports are rejected, not taken for closed ones.
	fails(t, cs, "wait_for", map[string]any{"port": "99999", "closed": true}, "1 to 65535")
	fails(t, cs, "wait_for", map[string]any{"port": "localhost:http", "closed": true}, "1 to 65535")
	// A name that does not resolve says nothing about the port.
	fails(t, cs, "wait_for", map[string]any{"port": "no-such-host.invalid:22", "closed": true, "timeout": 1}, "timed out")
}

func TestWaitURLRedirectAndInsecure(t *testing.T) {
	cs := connect(t, Config{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.Write([]byte("login page"))
	}))
	defer srv.Close()
	// The redirect itself is seen when a 3xx status is asked for.
	contains(t, ok(t, cs, "wait_for", map[string]any{"url": srv.URL + "/", "status": 302, "insecure": true, "timeout": 5}), "yes", "302")
	// Otherwise it is followed, as before.
	contains(t, ok(t, cs, "wait_for", map[string]any{"url": srv.URL + "/", "contains": "login page", "insecure": true, "timeout": 5}), "yes", "200")
}

// tail runs a fileTail check by hand.
func tail(t *testing.T, path string, pattern string, existing bool) waitCheck {
	t.Helper()
	check, _, err := waitFile(waitIn{File: path, Pattern: pattern, Existing: existing}, regexp.MustCompile(pattern), nil)
	if err != nil {
		t.Fatal(err)
	}
	return check
}

func mustCheck(t *testing.T, check waitCheck, want bool, seen string) {
	t.Helper()
	got, s, err := check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != want || !strings.Contains(s, seen) {
		t.Fatalf("check = %v, %q; want %v, %q", got, s, want, seen)
	}
}

func TestWaitFileRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.txt")
	os.WriteFile(path, []byte("starting\n"), 0o644)
	check := tail(t, path, "ready", false)
	mustCheck(t, check, false, "")
	// Overwritten with longer content between two checks.
	os.WriteFile(path, []byte("ready: listening on 8080\n"), 0o644)
	got, _, _ := check(context.Background())
	if !got {
		mustCheck(t, check, true, "matched: ready: listening on 8080")
	}
}

func TestWaitFileRotated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o644)
	check := tail(t, path, "^ready$", false)
	mustCheck(t, check, false, "")
	// Rotated by rename, and the new file already longer than the offset.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("ready\nmore lines that make it longer\n"), 0o644)
	got, _, _ := check(context.Background())
	if !got {
		mustCheck(t, check, true, "matched: ready")
	}
}

func TestWaitFileCRLFAndNoNewline(t *testing.T) {
	dir := t.TempDir()
	crlf := filepath.Join(dir, "win.log")
	os.WriteFile(crlf, []byte("booting\r\nserver ready\r\n"), 0o644)
	mustCheck(t, tail(t, crlf, "ready$", true), true, "matched: server ready")

	last := filepath.Join(dir, "last")
	os.WriteFile(last, []byte("a\nready"), 0o644)
	check := tail(t, last, "^ready$", true)
	// The unterminated line may still grow: it matches once it stayed put.
	mustCheck(t, check, false, "")
	mustCheck(t, check, true, "matched: ready")

	// A line that grows between checks is not matched early.
	grow := filepath.Join(dir, "grow")
	os.WriteFile(grow, []byte("rea"), 0o644)
	check = tail(t, grow, "^rea$", true)
	mustCheck(t, check, false, "")
	os.WriteFile(grow, []byte("ready"), 0o644)
	mustCheck(t, check, false, "")
}

func TestWaitFileSkipsFragments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.log")
	os.WriteFile(path, nil, 0o644)
	check := tail(t, path, "^NEEDLE", false)
	mustCheck(t, check, false, "")
	// More than tailRead bytes at once: the read starts inside a line that
	// ends in "NEEDLE...", which must not count as a line of its own.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	line := strings.Repeat("x", tailRead) + "NEEDLE in the middle\n"
	f.WriteString(line + "short\n")
	f.Close()
	mustCheck(t, check, false, "")
	// Lines after the fragment are matched.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("NEEDLE at the start\n")
	f.Close()
	mustCheck(t, check, true, "matched: NEEDLE at the start")
}

func TestHelperFailed(t *testing.T) {
	ctx := context.Background()
	if done, err := helperFailed(ctx, result{ExitCode: 1, Output: "sudo: a password is required\n"}, nil, "journalctl"); !done || err == nil || !strings.Contains(err.Error(), "a password is required") {
		t.Errorf("non-zero exit: %v %v", done, err)
	}
	if done, err := helperFailed(ctx, result{TimedOut: true}, nil, "systemctl"); !done || err != nil {
		t.Errorf("timeout: %v %v", done, err)
	}
	if done, err := helperFailed(ctx, result{Output: "x"}, nil, "systemctl"); done || err != nil {
		t.Errorf("success: %v %v", done, err)
	}
}
