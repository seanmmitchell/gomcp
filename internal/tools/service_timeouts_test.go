package tools

import (
	"strings"
	"testing"
	"time"
)

func TestServiceTimeoutReport(t *testing.T) {
	for _, name := range []string{"service", "systemctl status"} {
		for _, part := range []string{"", "partial\n"} {
			out := serviceReport(name, result{TimedOut: true, Output: part, ExitCode: 3}, 30*time.Second)
			if strings.Contains(out, "exit code") || !strings.Contains(out, name+" timed out after 30s") || !strings.HasPrefix(out, part) {
				t.Errorf("report: %q", out)
			}
		}
		want := "inactive"
		if name == "service" {
			want += "\n[service exit code 3]"
		}
		if got := serviceReport(name, result{Output: "inactive\n", ExitCode: 3}, 30*time.Second); got != want {
			t.Errorf("inactive: %q", got)
		}
	}
}
