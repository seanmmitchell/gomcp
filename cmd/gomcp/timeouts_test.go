package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestTimeoutFlags(t *testing.T) {
	parse := func(args ...string) (options, error) {
		var o options
		fs := flagSet("serve", &o, &bytes.Buffer{})
		if err := fs.Parse(args); err != nil {
			return o, err
		}
		return o, o.checkEnv(fs)
	}

	t.Setenv("JOB_HANDOFF", "")
	o, err := parse()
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
	o, err = parse("--max-timeout", "2d", "--wait-timeout", "90s")
	if err != nil {
		t.Fatal(err)
	}
	cfg = o.toolsConfig(nil)
	if !cfg.BackgroundOnTimeout || cfg.JobHandoff != 5*time.Second || cfg.DefaultTimeout != 20*time.Minute || cfg.MaxTimeout != 48*time.Hour ||
		cfg.WaitTimeout != 90*time.Second || cfg.WaitMaxTimeout != 3*time.Hour ||
		cfg.JobTimeout >= 0 || cfg.JobMaxTimeout != 30*24*time.Hour {
		t.Errorf("from env and flags: %+v", cfg)
	}
	if o, err = parse("--job-timeout", "0", "--job-max-timeout", "none"); err != nil || o.jobTimeout >= 0 || o.jobMaxTimeout >= 0 {
		t.Errorf("0 and none: %v %+v", err, o)
	}
	if o, err = parse("--background-on-timeout=false"); err != nil || o.toolsConfig(nil).BackgroundOnTimeout {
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
		o, err = parse()
		if got := o.toolsConfig(nil).JobHandoff; err != nil || got != tc.want {
			t.Errorf("JOB_HANDOFF=%s: got %v, %v, want %v", tc.value, got, err, tc.want)
		}
		t.Setenv("JOB_HANDOFF", "10s")
		o, err = parse("--job-handoff", tc.value)
		if got := o.toolsConfig(nil).JobHandoff; err != nil || got != tc.want {
			t.Errorf("--job-handoff %s: got %v, %v, want %v", tc.value, got, err, tc.want)
		}
	}
	t.Setenv("JOB_HANDOFF", "invalid")
	if _, err = parse(); err == nil || !strings.Contains(err.Error(), "JOB_HANDOFF") {
		t.Errorf("bad JOB_HANDOFF: %v", err)
	}
	if o, err = parse("--job-handoff", "750ms"); err != nil || o.toolsConfig(nil).JobHandoff != 15*time.Second {
		t.Errorf("flag did not replace bad JOB_HANDOFF: %v", err)
	}
	t.Setenv("JOB_HANDOFF", "")

	// Bad values: an error, from a flag or from the environment, unless
	// a flag replaces the bad variable.
	for _, args := range [][]string{{"--timeout", "0"}, {"--timeout", "none"}, {"--wait-timeout", "-5m"}, {"--job-timeout", "soon"}, {"--job-timeout", "0s"}, {"--job-handoff", "-1s"}} {
		if _, err := parse(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	t.Setenv("GOMCP_WAIT_TIMEOUT", "a while")
	if _, err := parse(); err == nil || !strings.Contains(err.Error(), "GOMCP_WAIT_TIMEOUT") {
		t.Errorf("bad GOMCP_WAIT_TIMEOUT: %v", err)
	}
	if code, _, stderr := runArgs("tools"); code != 1 || !strings.Contains(stderr, "GOMCP_WAIT_TIMEOUT") {
		t.Errorf("gomcp tools with a bad variable: exit %d, %s", code, stderr)
	}
	if _, err := parse("--wait-timeout", "30s"); err != nil {
		t.Errorf("a flag should replace the bad variable: %v", err)
	}
}
