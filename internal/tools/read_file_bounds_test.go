package tools

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFileBudgetAndLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		budget, offset, limit int
		want                  string
	}{
		{1, 1, 1, "a"}, {150, 1, 0, "alpha\nbeta\ngamma\n"}, {200, 1, 0, "alpha\nbeta\ngamma\n"},
		{4096, 1, math.MaxInt, "alpha\nbeta\ngamma\n"}, {4096, 2, math.MaxInt, "beta\ngamma\n[lines 2-3 of 3]"},
	} {
		r := registry{cfg: Config{MaxOutput: tc.budget}}
		out, err := r.readFile(t.Context(), readIn{Path: path, Offset: tc.offset, Limit: tc.limit})
		if err != nil || !strings.HasPrefix(out, tc.want) {
			t.Errorf("%+v: %q %v", tc, out, err)
		}
	}
}
