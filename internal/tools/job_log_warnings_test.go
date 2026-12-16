package tools

import (
	"os"
	"strings"
	"testing"
	"time"
)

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
	for _, size := range []int64{largeJobLog - 1, largeJobLog} {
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
