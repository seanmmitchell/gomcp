package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobLogWarningOffset(t *testing.T) {
	original := largeJobLog
	largeJobLog = 179
	defer func() { largeJobLog = original }()
	for _, title := range []string{"", "Demo title"} {
		dir := t.TempDir()
		cs := connect(t, Config{JobBackend: "pipe", DataDir: dir, MaxOutput: 160})
		path := filepath.Join(dir, "jobs")
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		m := newJobManager(path, "", "pipe", nil)
		if err := m.save(jobMeta{ID: 1, Backend: "pipe", Title: title, Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(1, ".exit"), []byte("0"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(1, ".log"), []byte(strings.Repeat("A", 180)), 0600); err != nil {
			t.Fatal(err)
		}
		text := ok(t, cs, "job_output", map[string]any{"id": 1, "offset": 0})
		if !strings.Contains(text, "next offset 180") || strings.Contains(text, "warning: log") != (title == "") {
			t.Fatalf("clipped stream header: %q", text)
		}
		if mark, err := m.readMark(1); err != nil || mark != 180 {
			t.Fatalf("cursor %d: %v", mark, err)
		}
	}

}

func TestLargeJobLogWarning(t *testing.T) {
	if largeJobLog != 1<<30 {
		t.Fatal("unexpected threshold")
	}
	original := largeJobLog
	largeJobLog = 100
	defer func() { largeJobLog = original }()
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(1, ".exit"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(m.path(1, ".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, size := range []int64{largeJobLog - 1, largeJobLog, largeJobLog + 1} {
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		list, err := (&registry{jobs: m}).jobList(t.Context(), jobListIn{})
		if err != nil {
			t.Fatal(err)
		}
		out, err := m.output(t.Context(), j, outputOpts{Offset: &size, Max: 1000})
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{out, list} {
			if strings.Contains(text, "warning: log") != (size >= largeJobLog) {
				t.Errorf("size %d: %s", size, text)
			}
		}
	}
}
