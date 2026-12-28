package tools

import (
	"strings"
	"testing"
)

func TestCompleteGlobValidation(t *testing.T) {
	r := registry{cfg: Config{MaxOutput: 1000}}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, pattern := range []string{"python[", "a*[", "python*[0-9", "a*b*[x-]"} {
		check := func(_ string, err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "bad glob") {
				t.Errorf("%s: %v", pattern, err)
			}
		}
		check(r.findFiles(t.Context(), findIn{Path: dir, Name: pattern}))
		check(r.searchText(t.Context(), searchIn{Path: dir, Glob: pattern, Pattern: "needle"}))
		check(r.listPackages(t.Context(), packagesIn{Filter: pattern}))
	}
	for _, pattern := range []string{"a[*]", "foo*[a-z]", "[*]*[0-9]", "*?*"} {
		if err := validateGlob(pattern); err != nil {
			t.Errorf("%s: %v", pattern, err)
		}
	}
}
