package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSocketDiagnostics(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	r := registry{cfg: Config{MaxOutput: 10000}}
	check := func(want string) {
		t.Helper()
		out, err := r.networkInfo(t.Context(), networkIn{})
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("wanted %q in sockets section, got %q, %v", want, out[max(0, strings.LastIndex(out, "== ")):], err)
		}
	}
	check("neither ss nor netstat")
	name := "ss"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	// An invalid executable is discoverable but fails to start.
	if err := os.WriteFile(filepath.Join(dir, name), []byte("invalid executable"), 0700); err != nil {
		t.Fatal(err)
	}
	check("ss -tulnp failed")
}
