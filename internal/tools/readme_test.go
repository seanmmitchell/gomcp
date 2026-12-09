package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
		spec, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			t.Errorf("specification for %s: %v", tool.Name, err)
			continue
		}
		t.Run(tool.Name, func(t *testing.T) {
			checkSpecParameters(t, string(spec), tool.InputSchema)
		})
	}
}

func checkSpecParameters(t *testing.T, spec string, inputSchema any) {
	t.Helper()
	var schema struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	if err := json.Unmarshal(mustJSON(t, inputSchema), &schema); err != nil {
		t.Fatal(err)
	}

	_, arguments, ok := strings.Cut(spec, "## Arguments\n")
	if !ok {
		t.Fatal("missing Arguments section")
	}
	arguments, _, _ = strings.Cut(arguments, "\n## ")
	// Argument rows have four columns: name, JSON type, required and meaning.
	for line := range strings.SplitSeq(arguments, "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		columns := strings.SplitN(line, " | ", 4)
		if len(columns) != 4 {
			t.Fatalf("malformed argument row: %s", line)
		}
		name := strings.Trim(strings.TrimPrefix(columns[0], "| "), "`")
		if _, ok := schema.Properties[name]; !ok {
			t.Errorf("unexpected or duplicate argument %q", name)
			continue
		}
		delete(schema.Properties, name)
		required := columns[2] == "Yes" || columns[2] == "Stateful only"
		if required != slices.Contains(schema.Required, name) {
			t.Errorf("incorrect required field for %q: %s", name, columns[2])
		}
	}
	for name := range schema.Properties {
		t.Errorf("missing argument %q", name)
	}
}
