//go:build unix

package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestForegroundSignalStatus(t *testing.T) {
	needShell(t)
	cs := connect(t, Config{JobBackend: "pipe", Shell: []string{"bash", "-c"}})
	for _, tc := range []struct {
		command, want string
		code          int
	}{
		{"kill -TERM $$", "[killed by SIGTERM] [exit code 143]", 143},
		{"kill -KILL $$", "[killed by SIGKILL] [exit code 137]", 137},
		{"trap 'exit 7' TERM; kill -TERM $$", "[exit code 7]", 7},
		{"exit 143", "[exit code 143]", 143},
	} {
		for _, extend := range []bool{false, true} {
			got := ok(t, cs, "bash", map[string]any{"command": tc.command, "background_on_timeout": extend})
			if got != tc.want {
				t.Errorf("%q (extend=%v): got %q, want %q", tc.command, extend, got, tc.want)
			}
		}
		res, err := run(t.Context(), runOpts{}, "bash", "-c", tc.command)
		if err != nil || res.ExitCode != tc.code || res.TimedOut {
			t.Errorf("run %q: %+v, %v", tc.command, res, err)
		}
	}
}

func TestPipeSignalStatus(t *testing.T) {
	needShell(t)
	for _, mode := range []string{"immediate", "early", "extension"} {
		for sig, code := range map[string]int{"TERM": 143, "KILL": 137} {
			t.Run(mode+"/"+sig, func(t *testing.T) {
				cfg := Config{DataDir: t.TempDir(), JobBackend: "pipe", Shell: []string{"bash", "-c"}, JobHandoff: 100 * time.Millisecond}
				cs := connect(t, cfg)
				args := map[string]any{"command": "echo ready; exec sleep 30"}
				switch mode {
				case "immediate":
					args["background"] = true
				case "extension":
					args["timeout"], args["background_on_timeout"] = 1, true
				}
				id := jobID(t, ok(t, cs, "bash", args))
				contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "ready", "wait": 5}), "ready")
				msg := ok(t, cs, "job_kill", map[string]any{"id": id, "signal": sig})
				want := fmt.Sprintf("killed by SIG%s (exit code %d)", sig, code)
				contains(t, msg, want)
				// Another registry can only recover the cause from disk.
				peer := connect(t, cfg)
				contains(t, ok(t, peer, "wait_for", map[string]any{"job": id, "timeout": 5}), "yes", want)
				contains(t, ok(t, peer, "job_list", nil), want)
				contains(t, ok(t, peer, "job_output", map[string]any{"id": id}), want)
				m := newJobManager(filepath.Join(cfg.DataDir, "jobs"), "", "pipe", cfg.Shell)
				j, err := m.load(id)
				if err != nil {
					t.Fatal(err)
				}
				if st := m.state(t.Context(), j); st.short() != "SIG"+sig || st.Exit == nil || *st.Exit != code {
					t.Errorf("compact status %q, exit %v", st.short(), st.Exit)
				}
				data, err := os.ReadFile(m.path(id, ".exit"))
				if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(code) {
					t.Fatalf("exit file %q, %v", data, err)
				}
				ok(t, peer, "job_kill", map[string]any{"id": id, "remove": true})
				if _, err := os.Stat(m.path(id, ".signal")); !os.IsNotExist(err) {
					t.Errorf("signal file survived removal: %v", err)
				}
			})
		}
	}
}

func TestNumericExitWithoutSignal(t *testing.T) {
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	for _, value := range []string{"143", "-1", "0"} {
		if err := os.WriteFile(m.path(j.ID, ".exit"), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if st, ok := m.exitState(j); !ok || st.Text != "exited "+value || st.short() != st.Text {
			t.Errorf("exit %q: %+v", value, st)
		}
	}
	if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("143\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, record := range [][]byte{
		fmt.Appendf(nil, "%d 15\n", j.Started.Add(-time.Second).UnixNano()),
		fmt.Appendf(nil, "%d 9\n", j.Started.UnixNano()),
		[]byte("invalid"),
	} {
		if err := os.WriteFile(m.path(j.ID, ".signal"), record, 0600); err != nil {
			t.Fatal(err)
		}
		if st, ok := m.exitState(j); !ok || st.Text != "exited 143" {
			t.Errorf("mismatched signal record %q: %+v", record, st)
		}
	}
}
