package tools

import (
	"strings"
	"testing"
	"time"
)

func TestServiceTimeoutReport(t *testing.T) {
	for _, name := range []string{"service", "systemctl status"} {
		for _, part := range []string{"", "partial\n"} {
			out := serviceReport(name, result{TimedOut: true, Output: part}, 30*time.Second)
			if !strings.Contains(out, name+" timed out after 30s") || !strings.HasPrefix(out, part) {
				t.Errorf("report: %q", out)
			}
		}
		if got := serviceReport(name, result{Output: "inactive\n", ExitCode: 3}, 30*time.Second); got != "inactive" {
			t.Errorf("inactive: %q", got)
		}
	}
}
