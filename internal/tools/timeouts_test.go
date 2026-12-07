package tools

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		90 * time.Second:        "1m30s",
		time.Minute:             "1m",
		15 * time.Minute:        "15m",
		90 * time.Minute:        "1h30m",
		2 * time.Hour:           "2h",
		24 * time.Hour:          "24h",
		36 * time.Hour:          "36h",
		7 * 24 * time.Hour:      "7d",
		time.Hour + time.Second: "1h0m1s",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%s) = %q, want %q", d, got, want)
		}
		if back, err := ParseSince(FormatDuration(d)); err != nil || back != d {
			t.Errorf("ParseSince(FormatDuration(%s)) = %s, %v", d, back, err)
		}
	}
}

func TestTimeoutDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.DefaultTimeout != 15*time.Minute || c.MaxTimeout != 24*time.Hour ||
		c.WaitTimeout != time.Minute || c.WaitMaxTimeout != 2*time.Hour ||
		c.JobTimeout != 7*24*time.Hour || c.JobMaxTimeout != 0 {
		t.Errorf("defaults: %+v", c)
	}
	// A default above its maximum is lowered to it.
	c = Config{DefaultTimeout: time.Hour, MaxTimeout: time.Minute, WaitTimeout: time.Hour, WaitMaxTimeout: time.Minute}.withDefaults()
	if c.DefaultTimeout != time.Minute || c.WaitTimeout != time.Minute {
		t.Errorf("defaults above the maximum: %+v", c)
	}
	// A job cap lowers the default job limit, and replaces "no limit".
	for _, def := range []time.Duration{0, -1, 30 * 24 * time.Hour} {
		if c := (Config{JobTimeout: def, JobMaxTimeout: time.Hour}).withDefaults(); c.JobTimeout != time.Hour {
			t.Errorf("job timeout %s with a 1h cap = %s, want 1h", def, c.JobTimeout)
		}
	}
	if c := (Config{JobTimeout: -1, JobMaxTimeout: -1}).withDefaults(); c.JobTimeout >= 0 || c.JobMaxTimeout != 0 {
		t.Errorf("no job limits: %+v", c)
	}
}

func TestJobLimit(t *testing.T) {
	week := 7 * 24 * time.Hour
	cases := []struct {
		cfg       Config
		sec       int
		want      time.Duration
		situation string
		capped    bool
	}{
		{Config{}, 0, week, "default", false},
		{Config{}, 60, time.Minute, "asked for", false},
		{Config{}, -1, 0, "no limit", false},
		{Config{}, int(^uint(0) >> 1), time.Duration(1<<63-1) / time.Second * time.Second, "huge: no overflow", false},
		{Config{JobTimeout: -1}, 0, 0, "no default limit", false},
		{Config{JobMaxTimeout: time.Hour}, 0, time.Hour, "default under a cap", false},
		{Config{JobMaxTimeout: time.Hour}, 60, time.Minute, "under the cap", false},
		{Config{JobMaxTimeout: time.Hour}, 7200, time.Hour, "over the cap", true},
		{Config{JobMaxTimeout: time.Hour}, -1, time.Hour, "no limit under a cap", true},
	}
	for _, c := range cases {
		r := newRegistry(nil, c.cfg)
		got, note := r.jobLimit(c.sec)
		if got != c.want || (note != "") != c.capped {
			t.Errorf("%s: jobLimit(%d) = %s, %q; want %s, capped %v", c.situation, c.sec, got, note, c.want, c.capped)
		}
	}
}

// A job past its time limit is stopped (TERM, then KILL if it ignores
// TERM) and says why; one within its limit, or without one, is not.
func TestJobsExpire(t *testing.T) {
	t.Run("pipe", func(t *testing.T) {
		if !have("sh") {
			t.Skip("needs sh")
		}
		m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
		testExpire(t, m)
	})
	t.Run("tmux", func(t *testing.T) {
		m, _ := tmuxManager(t, "expire")
		testExpire(t, m)
	})
}

func testExpire(t *testing.T, m *jobManager) {
	ctx := context.Background()
	m.grace = time.Second
	dir := t.TempDir()
	short, err := m.start(ctx, "sleep 60", dir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubborn, err := m.start(ctx, "trap '' TERM; while :; do sleep 1; done", dir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	long, err := m.start(ctx, "sleep 60", dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	none, err := m.start(ctx, "sleep 60", dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, j := range []jobMeta{short, stubborn, long, none} {
			_, _ = m.kill(context.Background(), j, "KILL", false)
		}
	})
	if j, _ := m.load(none.ID); j.Deadline != nil {
		t.Errorf("a job without a limit has deadline %s", j.Deadline)
	}
	if got := m.expire(ctx); len(got) != 0 {
		t.Errorf("expired %d jobs before any deadline", len(got))
	}
	time.Sleep(1500 * time.Millisecond)

	got := m.expire(ctx)
	ids := map[int]bool{}
	for _, j := range got {
		ids[j.ID] = true
	}
	if len(got) != 2 || !ids[short.ID] || !ids[stubborn.ID] {
		t.Fatalf("expired %v, want jobs %d and %d", ids, short.ID, stubborn.ID)
	}
	for _, j := range []jobMeta{short, stubborn} {
		st := m.state(ctx, j)
		if st.Running || !strings.Contains(st.Text, "stopped at its time limit of 1s") {
			t.Errorf("job %d past its limit: %+v", j.ID, st)
		}
		if lt := limitText(j, st); lt != "1s" {
			t.Errorf("job %d limit text %q", j.ID, lt)
		}
	}
	for _, j := range []jobMeta{long, none} {
		if st := m.state(ctx, j); !st.Running {
			t.Errorf("job %d within its limit was stopped: %+v", j.ID, st)
		}
	}
	if lt := limitText(long, jobState{Running: true}); !strings.HasSuffix(lt, " left") {
		t.Errorf("running job limit text %q", lt)
	}
	if lt := limitText(none, jobState{Running: true}); lt != "none" {
		t.Errorf("job without a limit: limit text %q", lt)
	}
	// Removing the job removes the marker.
	m.removeJob(ctx, short)
	if _, err := os.Stat(m.path(short.ID, ".expired")); !os.IsNotExist(err) {
		t.Errorf("marker left after removal: %v", err)
	}
}

func TestBashBackgroundLimits(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	cs := connect(t, Config{JobBackend: "pipe"})
	got := ok(t, cs, "bash", map[string]any{"command": "sleep 30", "background": true})
	contains(t, got, "It is stopped after 7d, at ")
	defer ok(t, cs, "job_kill", map[string]any{"id": jobID(t, got), "signal": "KILL"})
	got = ok(t, cs, "bash", map[string]any{"command": "sleep 30", "background": true, "timeout": -1})
	contains(t, got, "It has no time limit")
	defer ok(t, cs, "job_kill", map[string]any{"id": jobID(t, got), "signal": "KILL"})
	contains(t, ok(t, cs, "job_list", nil), "LIMIT", " left", "none")

	// A job's own timeout is enforced.
	got = ok(t, cs, "bash", map[string]any{"command": "sleep 30", "background": true, "timeout": 1})
	contains(t, got, "It is stopped after 1s")
	id := jobID(t, got)
	time.Sleep(1500 * time.Millisecond)
	contains(t, ok(t, cs, "job_list", nil), "stopped at its time limit of 1s")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "stopped at its time limit of 1s")

	capped := connect(t, Config{JobBackend: "pipe", JobMaxTimeout: time.Hour})
	got = ok(t, capped, "bash", map[string]any{"command": "sleep 30", "background": true, "timeout": -1})
	contains(t, got, "It is stopped after 1h", "this server allows at most 1h")
	defer ok(t, capped, "job_kill", map[string]any{"id": jobID(t, got), "signal": "KILL"})
	got = ok(t, capped, "bash", map[string]any{"command": "sleep 30", "background": true, "timeout": 7200})
	contains(t, got, "It is stopped after 1h", "this server allows at most 1h")
	defer ok(t, capped, "job_kill", map[string]any{"id": jobID(t, got), "signal": "KILL"})
}

// wait_for has its own limits: bash's maximum no longer bounds it.
func TestWaitForOwnLimits(t *testing.T) {
	cs := connect(t, Config{MaxTimeout: time.Second, WaitTimeout: time.Second, WaitMaxTimeout: 2 * time.Second})
	fails(t, cs, "wait_for", map[string]any{"file": t.TempDir() + "/never"}, "timed out after 1s")
	fails(t, cs, "wait_for", map[string]any{"file": t.TempDir() + "/never", "timeout": 3600}, "timed out after 2s")
}

// A check cut short after SIGTERM (its gomcp exited, or the job_list call
// that ran it ended) leaves a job that ignores SIGTERM running, and the
// tmux wrapper outlives it too. A later check sends SIGKILL at once, not
// SIGTERM and another wait.
func TestJobsExpireAfterCutShortCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no process group signals")
	}
	t.Run("pipe", func(t *testing.T) {
		if !have("sh") {
			t.Skip("needs sh")
		}
		testExpireCutShort(t, newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"}))
	})
	t.Run("tmux", func(t *testing.T) {
		m, _ := tmuxManager(t, "expire-cut")
		testExpireCutShort(t, m)
	})
}

func testExpireCutShort(t *testing.T, m *jobManager) {
	ctx := context.Background()
	m.grace = 3 * time.Second
	j, err := m.start(ctx, "trap '' TERM; while :; do sleep 1; done", t.TempDir(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.kill(context.Background(), j, "KILL", false) })
	time.Sleep(1500 * time.Millisecond)
	cut, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if got := m.expire(cut); len(got) != 1 {
		t.Fatalf("the first check stopped %d jobs, want 1", len(got))
	}
	if st := m.state(ctx, j); !st.Running {
		t.Fatalf("the job ignores SIGTERM, yet it ended: %+v", st)
	}
	// As if m.grace had passed since.
	old := time.Now().Add(-m.grace - time.Second)
	if err := os.Chtimes(m.path(j.ID, ".expired"), old, old); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m.expire(ctx)
	if took := time.Since(start); took >= m.grace {
		t.Errorf("the second check took %s: it sent SIGTERM and waited again", took)
	}
	if st := m.state(ctx, j); st.Running || !strings.Contains(st.Text, "stopped at its time limit of 1s") {
		t.Errorf("after the second check: %+v", st)
	}
}
