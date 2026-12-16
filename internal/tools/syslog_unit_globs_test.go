package tools

import (
	"strings"
	"testing"
)

func TestSyslogUnitGlobs(t *testing.T) {
	r := &registry{}
	for _, unit := range []string{"ssh*", "ss?d", "ssh[ad].service"} {
		out, err := r.syslog(t.Context(), journalIn{Unit: unit}, 10)
		if out != "" || err == nil || !strings.Contains(err.Error(), "globs require journalctl") {
			t.Errorf("%s: %q %v", unit, out, err)
		}
	}
}
