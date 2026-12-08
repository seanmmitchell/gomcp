package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The README quotes tools/list for a stateful server with all tools enabled.
// Its two bash rows cover Unix process groups and Windows process trees.
func TestReadmeToolDescriptions(t *testing.T) {
	root := filepath.Join("..", "..")
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		stubBashAsRoot(t, false)
		// Discovery only checks for this executable. Pin the documented Unix
		// profile on systems such as macOS where timeout may be absent.
		if !have("timeout") {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "timeout"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}

	cfg := statefulConfig(t)
	cfg.Audit = &memAudit{}
	cfg.Shell = []string{"bash", "-lc"}
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	catalog, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(readme)
	for _, tool := range catalog.Tools {
		path := "docs/tools/" + tool.Name + ".md"
		row := "| [`" + tool.Name + "`](" + path + ") | " + tool.Description + " |"
		if !strings.Contains(doc, row) {
			t.Errorf("README needs the tools/list description for %s:\n%s", tool.Name, tool.Description)
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil {
			t.Errorf("specification for %s: %v", tool.Name, err)
		}
	}
}
