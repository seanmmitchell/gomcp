package tools

import (
	"strings"
	"testing"
)

func TestMemoryAvailability(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		warn        bool
	}{
		{"", "available unknown", false},
		{"bad", "available unknown", false},
		{"0 kB", "(0% free)", true},
		{"99 kB", "available of", true},
		{"100 kB", "(10% free)", false},
		{"500 kB", "(50% free)", false},
	} {
		mem := map[string]string{"MemTotal": "1000 kB"}
		if tc.value != "" {
			mem["MemAvailable"] = tc.value
		}
		var h Host
		h.readMemory(mem)
		status, warning := h.memoryStatus()
		if !strings.Contains(status, tc.want) || (warning != "") != tc.warn {
			t.Errorf("%q: %q %q", tc.value, status, warning)
		}
	}
}
