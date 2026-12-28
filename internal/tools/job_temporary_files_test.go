package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobTemporaryFiles(t *testing.T) {
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	files := []string{"7.json.42.tmp", "7.exit.42.tmp", "7.launch.42.tmp", "7.read.42.tmp", "70.json.42.tmp", "17.exit.42.tmp", "next.70.tmp", "7.info"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(m.dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.removeFiles(7)
	for _, name := range files {
		_, err := os.Stat(filepath.Join(m.dir, name))
		removed := strings.HasPrefix(name, "7.") && strings.HasSuffix(name, ".tmp")
		if removed && !os.IsNotExist(err) || !removed && err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
