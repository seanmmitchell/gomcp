package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sp(s string) *string { return &s }

// awkward values a session may export: quotes, newlines, shell syntax,
// a trailing newline, invalid UTF-8 and the empty string.
var awkward = map[string]string{
	"Q1":    `it's "quoted" \ back`,
	"Q2":    "two\nlines\n",
	"Q3":    "$(touch pwned) `id` $HOME ${X:-y} ; & | > < * ? [a] ~",
	"Q4":    "\xff\xfe latin-1 \xe9",
	"Q5":    "",
	"Q6":    "'",
	"Q7":    "'''\\'",
	"PATH_": "/opt/x/bin:/usr/bin",
}

func TestEnvDeltaEncodeParse(t *testing.T) {
	d := envDelta{"GONE": nil}
	for k, v := range awkward {
		d[k] = sp(v)
	}
	got := parseDelta(d.encode())
	if !got.equal(d) {
		t.Fatalf("round trip:\n got %v\nwant %v", got, d)
	}
	// A name the shell cannot set is dropped, from a file someone edited.
	if got := parseDelta([]byte("+A=1\x00+B-C=2\x00-$(x)\x00+=3\x00-D\x00")); len(got) != 2 || *got["A"] != "1" || got["D"] != nil {
		t.Errorf("bad names kept: %v", got)
	}
	set, unset := d.names()
	if len(set) != len(awkward) || !slices.Equal(unset, []string{"GONE"}) || !slices.IsSorted(set) {
		t.Errorf("names = %v / %v", set, unset)
	}
}

// TestEnvScript sources the generated script in sh and reads every value
// back byte for byte.
func TestEnvScript(t *testing.T) {
	if !have("sh") {
		t.Skip("no sh")
	}
	d := envDelta{"GONE": nil, "UID": sp("0"), "__gomcp_x": sp("1")}
	for k, v := range awkward {
		d[k] = sp(v)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "env.sh")
	if err := os.WriteFile(script, d.script(), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := string(d.script()); strings.Contains(s, "pwned") && !strings.Contains(s, "'$(touch pwned)") {
		t.Fatal("a value is outside quotes")
	}
	if s := string(d.script()); strings.Contains(s, "UID") || strings.Contains(s, "__gomcp_x") {
		t.Errorf("the script sets a variable sessions do not keep:\n%s", s)
	}
	for k, v := range awkward {
		cmd := exec.Command("sh", "-c", `. "$1" && printenv `+k+`; printf x`, "sh", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GONE=still here")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		// printenv sees only exported variables, and adds a newline.
		if got := strings.TrimSuffix(string(out), "\nx"); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	cmd := exec.Command("sh", "-c", `GONE=x; export GONE; . "$1"; printf '%s' "${GONE-unset}"`, "sh", script)
	if out, err := cmd.Output(); err != nil || string(out) != "unset" {
		t.Errorf("GONE: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatal("sourcing the script ran a command from a value")
	}
}

func TestEnvChanges(t *testing.T) {
	start := map[string]string{"HOME": "/h", "PATH": "/usr/bin", "LANG": "C", "PWD": "/h", "SHLVL": "1", "OLDPWD": "/x", "UID": "1000"}
	final := map[string]string{"HOME": "/h", "PATH": "/opt/bin:/usr/bin", "NEW": "1", "PWD": "/tmp", "SHLVL": "2",
		"OLDPWD": "/h", "BASH_FUNC_f%%": "() { :; }", "__gomcp_rc": "0", "GOMCP_SESSION": "s000000000000", "IFS": ":"}
	got := envChanges(start, final)
	want := envDelta{"PATH": sp("/opt/bin:/usr/bin"), "NEW": sp("1"), "LANG": nil, "OLDPWD": sp("/h")}
	if !got.equal(want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
}

func TestEnvApply(t *testing.T) {
	// Another call stored A and B; this one set C and unset D.
	cur := envDelta{"A": sp("other"), "B": sp("other"), "D": sp("1")}
	got := cur.apply(envDelta{"C": sp("new"), "D": nil})
	want := envDelta{"A": sp("other"), "B": sp("other"), "C": sp("new"), "D": nil}
	if !got.equal(want) {
		t.Errorf("apply = %v, want %v", got, want)
	}
	if !cur.equal(envDelta{"A": sp("other"), "B": sp("other"), "D": sp("1")}) {
		t.Error("apply changed its input")
	}
}

func TestParseEnvDump(t *testing.T) {
	env, ok := parseEnvDump([]byte("A=1\x00B=x=y\x00C=two\nlines\x00" + envEnd + "\x00"))
	if !ok || len(env) != 3 || env["B"] != "x=y" || env["C"] != "two\nlines" {
		t.Errorf("dump = %v %v", env, ok)
	}
	// A list without the end entry is cut short: no variables at all would
	// read as every one unset.
	for _, bad := range []string{"", "A=1\x00", "A=1\x00" + envEnd, envEnd + "\x00A=1\x00"} {
		if _, ok := parseEnvDump([]byte(bad)); ok {
			t.Errorf("%q taken for a complete dump", bad)
		}
	}
	if env, ok := parseEnvDump([]byte(envEnd + "\x00")); !ok || len(env) != 0 {
		t.Errorf("empty dump = %v %v", env, ok)
	}
}

func newTestSession(t *testing.T, s *sessionStore, topic string, workspace bool) sessionMeta {
	t.Helper()
	id, err := s.reserve()
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.create(id, topic, "client 1.0", workspace)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSessionStore(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(filepath.Join(dir, "sessions"), filepath.Join(dir, "ws"), 24*time.Hour)
	m := newTestSession(t, s, "fix nginx", true)
	if !validSessionID(m.ID) || m.Cwd != m.Workspace || m.Workspace != filepath.Join(dir, "ws", m.ID) || !m.Bash {
		t.Fatalf("new session = %+v", m)
	}
	if !isDir(m.Workspace) {
		t.Fatal("no workspace")
	}
	if _, err := os.Stat(s.path(m.ID, "env")); err != nil {
		t.Errorf("a new session has no env: %v", err)
	}
	for _, bad := range []string{"", "..", "../../etc", "s0A1B2C3D4E5F", "s0a1b2c3d4e5", "s0a1b2c3d4e5f0", "0a1b2c3d4e5f", "s0a1b2c3d4e5/", m.ID + "/../x", m.ID + "\n"} {
		if _, err := s.load(bad); err == nil || !strings.Contains(err.Error(), "not a session id") {
			t.Errorf("load(%q) = %v", bad, err)
		}
	}
	if _, err := s.load("s0a1b2c3d4e5f"); err == nil || !strings.Contains(err.Error(), "no session") {
		t.Errorf("unknown session: %v", err)
	}

	if err := s.applyEnv(m.ID, envDelta{"FOO": sp("bar"), "GONE": nil}); err != nil {
		t.Fatal(err)
	}
	if err := s.applyEnv(m.ID, envDelta{"X": sp("1")}); err != nil {
		t.Fatal(err)
	}
	got, err := s.env(m.ID)
	if want := (envDelta{"FOO": sp("bar"), "GONE": nil, "X": sp("1")}); err != nil || !got.equal(want) {
		t.Fatalf("env = %v (%v), want %v", got, err, want)
	}
	if b, _ := os.ReadFile(s.path(m.ID, "session.json")); strings.Contains(string(b), "bar") {
		t.Error("session.json holds a variable's value")
	}
	sub := filepath.Join(m.Workspace, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.setCwd(m.ID, sub); err != nil {
		t.Fatal(err)
	}
	used := m.LastUsed
	time.Sleep(10 * time.Millisecond)
	if m, err = s.use(m.ID, true); err != nil || m.Cwd != sub || !m.LastUsed.After(used) {
		t.Fatalf("use = %+v, %v", m, err)
	}

	m2 := newTestSession(t, s, "other", false)
	if m2.Workspace != "" || m2.Cwd != "" || m2.Bash {
		t.Errorf("a session without a workspace: %+v", m2)
	}
	// The most recently used first (times far apart: file times are coarse).
	now := time.Now()
	_ = os.Chtimes(s.path(m.ID, "used"), now.Add(-time.Hour), now.Add(-time.Hour))
	_ = os.Chtimes(s.path(m2.ID, "used"), now, now)
	if l := s.list(); len(l) != 2 || l[0].ID != m2.ID || l[1].Topic != "fix nginx" || l[1].Client != "client 1.0" {
		t.Errorf("list = %+v", l)
	}

	// Closing deletes the variables, once; a later save writes nothing.
	if ok, err := s.close(m.ID, false); !ok || err != nil {
		t.Fatalf("close: %v %v", ok, err)
	}
	if ok, _ := s.close(m.ID, false); ok {
		t.Error("closed twice")
	}
	for _, f := range []string{"env", "env.sh"} {
		if _, err := os.Stat(s.path(m.ID, f)); err == nil {
			t.Errorf("%s kept after close", f)
		}
	}
	if err := s.applyEnv(m.ID, envDelta{"SECRET": sp("x")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(m.ID, "env.sh")); err == nil {
		t.Error("a save after close wrote env.sh")
	}
	if _, err := s.use(m.ID, true); err == nil || !strings.Contains(err.Error(), "was closed") {
		t.Errorf("use after close: %v", err)
	}
	if m, _ := s.load(m.ID); m.Closed == nil || m.Expired {
		t.Errorf("closed session = %+v", m)
	}

	// Each shell consumes a snapshot of one committed env version.
	m3 := newTestSession(t, s, "snapshot", true)
	if err := s.applyEnv(m3.ID, envDelta{"VALUE": sp("first")}); err != nil {
		t.Fatal(err)
	}
	out, err := s.shellCall(m3.ID, callDeadline(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.applyEnv(m3.ID, envDelta{"VALUE": sp("second")}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(out, "restore.sh")); err != nil || string(b) != string((envDelta{"VALUE": sp("first")}).script()) {
		t.Fatalf("call snapshot changed: %q, %v", b, err)
	}
	if b, err := s.env(m3.ID); err != nil || !b.equal(envDelta{"VALUE": sp("second")}) {
		t.Fatalf("committed environment = %v, %v", b, err)
	}

	// A reservation that is not taken is freed.
	id, _ := s.reserve()
	s.discard(id)
	if _, err := os.Stat(s.path(id)); err == nil {
		t.Error("discard kept the reservation")
	}
	s.discard("../" + filepath.Base(dir)) // not an id: nothing happens
	if !isDir(dir) {
		t.Fatal("discard removed a directory that is not a session's")
	}
}

func TestSessionSweep(t *testing.T) {
	dir := t.TempDir()
	// Sessions keep the idle limit of the server that started them (24h),
	// whatever the sweeping server's is.
	s := newSessionStore(filepath.Join(dir, "sessions"), filepath.Join(dir, "ws"), 24*time.Hour)
	idle := newTestSession(t, s, "idle", true)
	used := newTestSession(t, s, "used", true)
	kept := newTestSession(t, s, "kept", true)
	inCall := newTestSession(t, s, "in a call", true)
	withJobs := newTestSession(t, s, "with jobs", true)
	forever := newTestSession(t, newSessionStore(s.dir, s.workspace, -1), "no limit", true)
	if err := os.WriteFile(filepath.Join(kept.Workspace, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.applyEnv(idle.ID, envDelta{"TOKEN": sp("secret")}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, m := range []sessionMeta{idle, kept, inCall, withJobs, forever} {
		if err := os.Chtimes(s.path(m.ID, "used"), old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Call records: one of a call still running (its deadline is ahead),
	// one past its deadline and one without a deadline, left by a gomcp
	// that died; and a reservation never taken.
	if _, err := s.shellCall(idle.ID, startupPrefix); err != nil {
		t.Fatal(err)
	}
	running, err := s.callDir(inCall.ID, callDeadline(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(running, old, old)
	past := s.path(used.ID, "calls", strconv.FormatInt(old.Unix(), 10)+"-1")
	stale := s.path(used.ID, "calls", "x")
	for _, d := range []string{past, stale} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(d, old, old)
	}
	orphan, _ := s.reserve()
	_ = os.Chtimes(s.path(orphan), old, old)

	busy := func(m sessionMeta) bool { return m.ID == withJobs.ID }
	got := s.sweep(time.Now(), 0, time.Hour, busy)
	slices.Sort(got)
	want := []string{idle.ID, kept.ID, withJobs.ID}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("expired %v, want %v", got, want)
	}
	if m, _ := s.load(idle.ID); m.Closed == nil || !m.Expired {
		t.Errorf("idle session = %+v", m)
	}
	if _, err := s.use(idle.ID, true); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("use of an expired session: %v", err)
	}
	if _, err := os.Stat(s.path(idle.ID, "env")); err == nil {
		t.Error("an expired session kept its variables")
	}
	if isDir(idle.Workspace) || !isDir(kept.Workspace) {
		t.Error("expiry must remove an empty workspace and keep one with files")
	}
	if !isDir(withJobs.Workspace) {
		t.Error("expiry removed the workspace of a session whose jobs still run")
	}
	for _, m := range []sessionMeta{used, inCall, forever} {
		if m, err := s.load(m.ID); err != nil || m.Closed != nil {
			t.Errorf("session %q expired: %+v %v", m.Topic, m, err)
		}
	}
	if !isDir(running) {
		t.Error("the record of a running call was removed")
	}
	if isDir(past) || isDir(stale) || isDir(s.path(orphan)) {
		t.Error("an old call record or reservation was kept")
	}
	// A closed session is forgotten once it has been closed for its limit,
	// and its workspace goes with it once its jobs are done.
	s.sweep(time.Now().Add(72*time.Hour), 0, time.Hour, busy)
	if _, err := s.load(withJobs.ID); err != nil || !isDir(withJobs.Workspace) {
		t.Fatal("forgot a workspace with a live job", err)
	}
	s.sweep(time.Now().Add(73*time.Hour), 0, time.Hour, nil)
	if _, err := s.load(idle.ID); err == nil {
		t.Error("a session closed long ago is still kept")
	}
	if isDir(withJobs.Workspace) {
		t.Error("an empty workspace kept for its jobs was not removed later")
	}
	if m, err := s.load(forever.ID); err != nil || m.Closed != nil {
		t.Errorf("a session without a limit expired: %+v %v", m, err)
	}
}

func TestSessionStoreRelative(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	s := newSessionStore("data/sessions", "ws", time.Hour)
	if !filepath.IsAbs(s.dir) || !filepath.IsAbs(s.workspace) {
		t.Fatalf("store paths are relative: %q %q", s.dir, s.workspace)
	}
	m := newTestSession(t, s, "rel", true)
	if !filepath.IsAbs(m.Workspace) {
		t.Errorf("workspace %q", m.Workspace)
	}
}

func TestClosedSessionRetriesSecretCleanupWithoutRetention(t *testing.T) {
	s := newSessionStore(t.TempDir(), "", -1)
	m := newTestSession(t, s, "cleanup", false)
	// An undeletable old env.sh makes close report its cleanup failure.
	blocker := s.path(m.ID, "env.sh", "busy")
	if err := os.MkdirAll(blocker, 0700); err != nil {
		t.Fatal(err)
	}
	if closed, err := s.close(m.ID, false); !closed || err == nil {
		t.Fatalf("close = %t, %v", closed, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"env", ".env.123.tmp", ".env.sh.123.tmp"} {
		if err := os.WriteFile(s.path(m.ID, name), []byte("test value"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.sweep(time.Now(), 0, time.Hour, nil)
	for _, name := range []string{"env", "env.sh", ".env.123.tmp", ".env.sh.123.tmp"} {
		if _, err := os.Stat(s.path(m.ID, name)); !os.IsNotExist(err) {
			t.Errorf("%s still exists: %v", name, err)
		}
	}
	if m, err := s.load(m.ID); err != nil || m.Closed == nil {
		t.Fatal("closed record lost", err)
	}
}

func TestSweepFinishesInterruptedRetirement(t *testing.T) {
	s := newSessionStore(t.TempDir(), "", time.Hour)
	m := newTestSession(t, s, "purging", false)
	if _, err := s.close(m.ID, false); err != nil {
		t.Fatal(err)
	}
	retired := filepath.Join(s.dir, ".retired-"+m.ID)
	if err := os.Rename(s.path(m.ID), retired); err != nil {
		t.Fatal(err)
	}
	if _, err := s.load(m.ID); err == nil {
		t.Fatal("retired session is visible")
	}
	s.sweep(time.Now(), 0, time.Hour, nil)
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatal("retired files survived sweep", err)
	}
}
