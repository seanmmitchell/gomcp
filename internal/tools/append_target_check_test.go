package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppendTargetChanged(t *testing.T) {
	dir := t.TempDir()
	target, other := filepath.Join(dir, "resolved"), filepath.Join(dir, "other")
	for _, p := range []string{target, other} {
		if err := os.WriteFile(p, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Model the path resolving to another regular file after target selection.
	if err := appendFile(t.Context(), other, target, []byte("new"), writeOpts{}); err == nil {
		t.Fatal("accepted different target")
	}
	for _, p := range []string{target, other} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "old" {
			t.Errorf("unexpected content %q: %v", data, err)
		}
	}
	if err := appendFile(t.Context(), target, target, []byte("new"), writeOpts{}); err != nil {
		t.Fatal(err)
	}
}
