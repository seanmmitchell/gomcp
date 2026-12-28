package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func parseServeFlags(args ...string) (options, error) {
	var o options
	fs := flagSet("serve", &o, &bytes.Buffer{})
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	return o, o.checkEnv(fs)
}

func TestIgnoredHandoffEnv(t *testing.T) {
	t.Setenv("JOB_HANDOFF", "8s")
	if _, _, stderr := runArgs("tools"); strings.Contains(stderr, "GOMCP_JOB_HANDOFF") {
		t.Fatalf("valid setting warned: %s", stderr)
	}
	for _, tc := range []struct {
		ignored string
		env     string
		args    []string
		want    time.Duration
	}{
		{"10s", "", nil, 15 * time.Second},
		{"", "8s", nil, 8 * time.Second},
		{"ignored-value", "8s", nil, 8 * time.Second},
		{"10s", "8s", []string{"--job-handoff=12s"}, 12 * time.Second},
	} {
		t.Setenv("GOMCP_JOB_HANDOFF", tc.ignored)
		t.Setenv("JOB_HANDOFF", tc.env)
		o, err := parseServeFlags(tc.args...)
		if err != nil || o.jobHandoff != tc.want {
			t.Fatalf("JOB_HANDOFF=%q, flags %v: got %v, %v", tc.env, tc.args, o.jobHandoff, err)
		}
		for _, cmd := range []string{"serve", "call-service", "tools"} {
			args := []string{cmd}
			if cmd != "tools" {
				args = append(args, "--mode=invalid") // stop after logging, before serving
			}
			_, _, stderr := runArgs(append(args, tc.args...)...)
			if strings.Count(stderr, "GOMCP_JOB_HANDOFF") != 1 ||
				!strings.Contains(stderr, "use JOB_HANDOFF or --job-handoff") ||
				(tc.ignored != "" && strings.Contains(stderr, tc.ignored)) {
				t.Errorf("%v: unexpected warning: %s", args, stderr)
			}
		}
	}
}

func TestTimeoutFlags(t *testing.T) {
	t.Setenv("JOB_HANDOFF", "")
	o, err := parseServeFlags()
	if err != nil {
		t.Fatal(err)
	}
	cfg := o.toolsConfig(nil)
	if cfg.BackgroundOnTimeout || cfg.JobHandoff != 15*time.Second || cfg.DefaultTimeout != 15*time.Minute || cfg.MaxTimeout != 24*time.Hour ||
		cfg.WaitTimeout != time.Minute || cfg.WaitMaxTimeout != 2*time.Hour ||
		cfg.JobTimeout != 7*24*time.Hour || cfg.JobMaxTimeout >= 0 {
		t.Errorf("defaults: %+v", cfg)
	}

	t.Setenv("GOMCP_TIMEOUT", "20m")
	t.Setenv("JOB_HANDOFF", "5s")
	t.Setenv("GOMCP_BACKGROUND_ON_TIMEOUT", "true")
	t.Setenv("GOMCP_WAIT_MAX_TIMEOUT", "3h")
	t.Setenv("GOMCP_JOB_TIMEOUT", "none")
	t.Setenv("GOMCP_JOB_MAX_TIMEOUT", "30d")
	o, err = parseServeFlags("--max-timeout", "2d", "--wait-timeout", "90s")
	if err != nil {
		t.Fatal(err)
	}
	cfg = o.toolsConfig(nil)
	if !cfg.BackgroundOnTimeout || cfg.JobHandoff != 5*time.Second || cfg.DefaultTimeout != 20*time.Minute || cfg.MaxTimeout != 48*time.Hour ||
		cfg.WaitTimeout != 90*time.Second || cfg.WaitMaxTimeout != 3*time.Hour ||
		cfg.JobTimeout >= 0 || cfg.JobMaxTimeout != 30*24*time.Hour {
		t.Errorf("from env and flags: %+v", cfg)
	}
	if o, err = parseServeFlags("--job-timeout", "0", "--job-max-timeout", "none"); err != nil || o.jobTimeout >= 0 || o.jobMaxTimeout >= 0 {
		t.Errorf("0 and none: %v %+v", err, o)
	}
	if o, err = parseServeFlags("--background-on-timeout=false"); err != nil || o.toolsConfig(nil).BackgroundOnTimeout {
		t.Errorf("flag did not override the handoff default: %v", err)
	}
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"none", noLimit},
		{"0", noLimit},
		{"0s", noLimit},
		{"1ms", 15 * time.Second},
		{"4999ms", 15 * time.Second},
		{"5s", 5 * time.Second},
		{"5.5s", 5500 * time.Millisecond},
	} {
		t.Setenv("JOB_HANDOFF", tc.value)
		o, err = parseServeFlags()
		if got := o.toolsConfig(nil).JobHandoff; err != nil || got != tc.want {
			t.Errorf("JOB_HANDOFF=%s: got %v, %v, want %v", tc.value, got, err, tc.want)
		}
		t.Setenv("JOB_HANDOFF", "10s")
		o, err = parseServeFlags("--job-handoff", tc.value)
		if got := o.toolsConfig(nil).JobHandoff; err != nil || got != tc.want {
			t.Errorf("--job-handoff %s: got %v, %v, want %v", tc.value, got, err, tc.want)
		}
	}
	t.Setenv("JOB_HANDOFF", "invalid")
	if _, err = parseServeFlags(); err == nil || !strings.Contains(err.Error(), "JOB_HANDOFF") {
		t.Errorf("bad JOB_HANDOFF: %v", err)
	}
	if o, err = parseServeFlags("--job-handoff", "750ms"); err != nil || o.toolsConfig(nil).JobHandoff != 15*time.Second {
		t.Errorf("flag did not replace bad JOB_HANDOFF: %v", err)
	}
	t.Setenv("JOB_HANDOFF", "")

	// Bad values: an error, from a flag or from the environment, unless
	// a flag replaces the bad variable.
	for _, args := range [][]string{{"--timeout", "0"}, {"--timeout", "none"}, {"--wait-timeout", "-5m"}, {"--job-timeout", "soon"}, {"--job-timeout", "0s"}, {"--job-handoff", "-1s"}} {
		if _, err := parseServeFlags(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	t.Setenv("GOMCP_WAIT_TIMEOUT", "a while")
	if _, err := parseServeFlags(); err == nil || !strings.Contains(err.Error(), "GOMCP_WAIT_TIMEOUT") {
		t.Errorf("bad GOMCP_WAIT_TIMEOUT: %v", err)
	}
	if code, _, stderr := runArgs("tools"); code != 1 || !strings.Contains(stderr, "GOMCP_WAIT_TIMEOUT") {
		t.Errorf("gomcp tools with a bad variable: exit %d, %s", code, stderr)
	}
	if _, err := parseServeFlags("--wait-timeout", "30s"); err != nil {
		t.Errorf("a flag should replace the bad variable: %v", err)
	}
}

func TestHTTPLimitFlags(t *testing.T) {
	t.Setenv("GOMCP_HTTP_READ_TIMEOUT", "")
	t.Setenv("GOMCP_HTTP_MAX_CONNECTIONS", "")
	t.Setenv("GOMCP_HTTP_MAX_CONNECTIONS_PER_SESSION", "")
	check := func(wantRead time.Duration, wantConns, wantSession int, args ...string) {
		t.Helper()
		o, err := parseServeFlags(args...)
		if err != nil {
			t.Fatal(err)
		}
		if o.httpReadTimeout != wantRead || o.httpMaxConnections != wantConns || o.httpMaxConnectionsPerSession != wantSession {
			t.Errorf("got read timeout %v, connections %d and calls per session %d; want %v, %d and %d",
				o.httpReadTimeout, o.httpMaxConnections, o.httpMaxConnectionsPerSession, wantRead, wantConns, wantSession)
		}
	}
	check(5*time.Minute, 400, 40)
	t.Setenv("GOMCP_HTTP_READ_TIMEOUT", " 2m ")
	t.Setenv("GOMCP_HTTP_MAX_CONNECTIONS", " 50 ")
	t.Setenv("GOMCP_HTTP_MAX_CONNECTIONS_PER_SESSION", " 5 ")
	check(2*time.Minute, 50, 5)
	check(time.Second, 6, 2, "--http-read-timeout=1s", "--http-max-connections=6", "--http-max-connections-per-session=2")

	for _, tc := range []struct{ flag, env, valid string }{
		{"http-read-timeout", "GOMCP_HTTP_READ_TIMEOUT", "30s"},
		{"http-max-connections", "GOMCP_HTTP_MAX_CONNECTIONS", "12"},
		{"http-max-connections-per-session", "GOMCP_HTTP_MAX_CONNECTIONS_PER_SESSION", "3"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			for _, invalid := range []string{"0", "-1", "invalid", "999999999999999999999999999"} {
				if _, err := parseServeFlags("--" + tc.flag + "=" + invalid); err == nil {
					t.Errorf("--%s=%q was accepted", tc.flag, invalid)
				}
				t.Setenv(tc.env, invalid)
				if _, err := parseServeFlags(); err == nil || !strings.Contains(err.Error(), tc.env) {
					t.Errorf("%s=%q: %v", tc.env, invalid, err)
				}
				if _, err := parseServeFlags("--" + tc.flag + "=" + tc.valid); err != nil {
					t.Errorf("explicit flag did not override %s=%q: %v", tc.env, invalid, err)
				}
			}
		})
	}
}
