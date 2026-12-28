package tools

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestJobListSelection(t *testing.T) {
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	r := registry{jobs: m}
	// The newest job has no exit code. The limit must apply after filtering.
	for id := 1; id <= 4; id++ {
		if err := m.save(jobMeta{ID: id, Backend: "pipe", Started: time.Now(), Command: "cmd" + strconv.Itoa(id)}); err != nil {
			t.Fatal(err)
		}
		if id == 2 || id == 3 {
			if err := os.WriteFile(m.path(id, ".exit"), []byte(strconv.Itoa(id)), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	list := func(budget int, state string, limit int) string {
		t.Helper()
		r.cfg.MaxOutput = budget
		out, err := r.jobList(t.Context(), jobListIn{State: state, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(out), " ")
	}
	full := list(4096, " ExIt ", 2)
	if !strings.Contains(full, "3 exited 3") || !strings.Contains(full, "2 exited 2") ||
		strings.Index(full, "cmd3") >= strings.Index(full, "cmd2") || strings.Contains(full, "cmd1") || strings.Contains(full, "cmd4") {
		t.Fatalf("filtered table: %s", full)
	}
	if got := list(40, "exit", 2); got != "job 3 exited 3 job 2 exited 2" {
		t.Errorf("compact: %s", got)
	}
	if got := list(40, "exited", 1); got != "job 3 exited 3" {
		t.Errorf("newest match: %s", got)
	}
	if got := list(4096, "", 1); !strings.Contains(got, "cmd4") || strings.Contains(got, "cmd3") {
		t.Errorf("newest job: %s", got)
	}
	if got := list(4096, "", 0); !strings.Contains(got, "cmd1") || strings.Index(got, "cmd1") >= strings.Index(got, "cmd4") {
		t.Errorf("default order: %s", got)
	}
	if got := list(4096, "absent", 0); got != "no background jobs match" {
		t.Errorf("unexpected matches: %s", got)
	}
	if _, err := r.jobList(t.Context(), jobListIn{Limit: -1}); err == nil {
		t.Error("negative limit accepted")
	}
	gone := jobState{Text: "gone (its tmux session no longer exists)"}
	if !gone.matchesListFilter("gone") || !gone.matchesListFilter("ended") || (jobState{Text: "ended"}).matchesListFilter("gone") {
		t.Error("gone must distinguish missing tmux sessions from other ended jobs")
	}
}
