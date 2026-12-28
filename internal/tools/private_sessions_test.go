package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateSessionIdentity(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := (&registry{cfg: Config{ReadOnly: true, DataDir: root}}).private()
	// Keep the same directory identity but use a different path outside the data root.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Rename(dir, alias); err != nil {
		t.Fatal(err)
	}
	if err := p.check(filepath.Join(alias, "session.json")); err == nil {
		t.Error("session identity missed by path check")
	}
	f, err := os.Open(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := p.checkOpen(f); err == nil {
		t.Error("session identity missed by descriptor check")
	}
}
