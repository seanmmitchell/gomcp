//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSudo puts a sudo and a timeout first in PATH that log their calls to
// the returned file. sudo runs any command without a password, and
// timeout as policy says: "password" (allowed with a password only, as
// under `%sudo ALL=(ALL:ALL) ALL` plus a NOPASSWD rule for the helpers),
// "allowed" (no password) or "denied" (not in the rules). Like the real
// one, `sudo -n -l` needs no password once a rule is NOPASSWD. With long,
// `sudo -ll timeout` shows the rule that allows timeout, as sudo 1.9.15
// and later do (in sudo 1.9.17's words); without it, only the command. It
// also resets the probe, which the test runs again.
func fakeSudo(t *testing.T, policy string, long bool) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	rule := "/usr/bin/timeout\n" // what `sudo -ll timeout` shows
	switch {
	case long && policy == "password":
		rule = "Sudoers entry: /etc/sudoers\n    RunAsUsers: ALL\n    RunAsGroups: ALL\n" +
			"    Commands:\n\tALL\n    Matched: /usr/bin/timeout\n"
	case long:
		rule = "Sudoers entry: /etc/sudoers.d/gomcp\n    RunAsUsers: root\n    Options: !authenticate\n" +
			"    Commands:\n\t/usr/bin/journalctl\n\t/usr/bin/timeout\n    Matched: /usr/bin/timeout\n"
	}
	sudo := `#!/bin/sh
echo "sudo $*" >> '` + calls + `'
[ "$1" = -n ] || { echo "sudo: want -n" >&2; exit 1; }
shift
case "$1" in -l|-ll)
	[ "$2" = timeout ] || exit 0
	[ "` + policy + `" != denied ] || exit 1
	[ "$1" = -ll ] || { echo /usr/bin/timeout; exit 0; }
	cat '` + filepath.Join(dir, "rule") + `'
	exit 0 ;;
esac
[ "$1" = -- ] && shift
if [ "$1" = timeout ]; then
	case "` + policy + `" in
	password) echo "sudo: a password is required" >&2; exit 1 ;;
	denied) echo "Sorry, user $(id -un) is not allowed to execute '/usr/bin/$*' as root on test." >&2; exit 1 ;;
	esac
fi
exec "$@"
`
	timeout := `#!/bin/sh
echo "timeout $*" >> '` + calls + `'
[ "$1" = -k ] || exit 125
shift 3
exec "$@"
`
	for name, script := range map[string]string{"sudo": sudo, "timeout": timeout, "rule": rule} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	saved := sudoTimeout
	sudoTimeout = sync.OnceValue(probeSudoTimeout)
	sudoTimeoutRefused.Store(false)
	t.Cleanup(func() {
		sudoTimeout = saved
		sudoTimeoutRefused.Store(false)
	})
	return calls
}

// sudoCalls returns the sudo calls logged by fakeSudo, and clears the log.
func sudoCalls(t *testing.T, calls string) []string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Remove(calls); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "sudo ") {
			out = append(out, l)
		}
	}
	return out
}

func TestRunSudoTimeoutProbe(t *testing.T) {
	// The helpers run whatever sudo allows timeout, and they run under it
	// only when sudo runs it without a password. Where sudo shows the rule
	// for timeout, the probe does not try it when that rule wants a
	// password: sudo would log that as a failed sudo.
	const list, try = "sudo -n -ll timeout", "sudo -n -- timeout -k 1 1 true"
	for _, tc := range []struct {
		policy  string
		long    bool
		probe   []string
		wrapped bool
	}{
		{"password", true, []string{list}, false},
		{"allowed", true, []string{list, try}, true},
		{"denied", true, []string{list}, false},
		{"password", false, []string{list, try}, false},
		{"allowed", false, []string{list, try}, true},
		{"denied", false, []string{list}, false},
	} {
		name := tc.policy
		if !tc.long {
			name += " before 1.9.15"
		}
		t.Run(name, func(t *testing.T) {
			calls := fakeSudo(t, tc.policy, tc.long)
			if got := sudoTimeout(); got != tc.wrapped {
				t.Errorf("sudoTimeout() = %v, want %v", got, tc.wrapped)
			}
			if got := sudoCalls(t, calls); strings.Join(got, "\n") != strings.Join(tc.probe, "\n") {
				t.Errorf("probe sudo calls = %q, want %q", got, tc.probe)
			}
			res, err := run(context.Background(), runOpts{Timeout: 10 * time.Second, Sudo: true}, "echo", "hello")
			if err != nil || res.ExitCode != 0 || res.Output != "hello\n" {
				t.Fatalf("run = %+v, %v; want the helper's output", res, err)
			}
			want := "sudo -n -- echo hello"
			if tc.wrapped {
				want = "sudo -n -- timeout -k 2 12 echo hello"
			}
			if got := sudoCalls(t, calls); len(got) != 1 || got[0] != want {
				t.Errorf("sudo calls = %q, want [%q]", got, want)
			}
		})
	}
}

func TestRunSudoTimeoutRefused(t *testing.T) {
	// When sudo refuses timeout although the probe passed (its rules
	// changed, or they differ by arguments), the helper runs without it, and
	// so do the calls after.
	for _, policy := range []string{"password", "denied"} {
		t.Run(policy, func(t *testing.T) {
			calls := fakeSudo(t, policy, true)
			sudoTimeout = func() bool { return true }
			res, err := run(context.Background(), runOpts{Timeout: 10 * time.Second, Sudo: true}, "echo", "hello")
			if err != nil || res.ExitCode != 0 || res.Output != "hello\n" {
				t.Fatalf("run = %+v, %v; want the helper's output", res, err)
			}
			want := []string{"sudo -n -- timeout -k 2 12 echo hello", "sudo -n -- echo hello"}
			if got := sudoCalls(t, calls); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("sudo calls = %q, want %q", got, want)
			}
			if _, err := run(context.Background(), runOpts{Timeout: 10 * time.Second, Sudo: true}, "echo", "again"); err != nil {
				t.Fatal(err)
			}
			if got := sudoCalls(t, calls); len(got) != 1 || got[0] != "sudo -n -- echo again" {
				t.Errorf("sudo calls after the refusal = %q, want only the command without timeout", got)
			}
		})
	}

	// A helper that exits with status 1 itself (journalctl --grep that
	// matched nothing) is not taken for a refusal.
	calls := fakeSudo(t, "allowed", true)
	if !sudoTimeout() {
		t.Fatal("sudoTimeout() = false, want true")
	}
	sudoCalls(t, calls) // the probe's
	res, err := run(context.Background(), runOpts{Timeout: 10 * time.Second, Sudo: true},
		"sh", "-c", `echo "-- No entries --"; exit 1`)
	if err != nil || res.ExitCode != 1 || res.Output != "-- No entries --\n" {
		t.Fatalf("run = %+v, %v; want the helper's output and exit status 1", res, err)
	}
	if got := sudoCalls(t, calls); len(got) != 1 || !strings.Contains(got[0], "timeout -k") || sudoTimeoutRefused.Load() {
		t.Errorf("sudo calls = %q (refused %v), want one call under timeout", got, sudoTimeoutRefused.Load())
	}
}
