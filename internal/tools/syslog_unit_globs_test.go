package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyslogUnitGlobs(t *testing.T) {
	r := &registry{}
	path := filepath.Join(t.TempDir(), "syslog")
	if err := os.WriteFile(path, []byte("sshd[1]: started\ncron[2]: scheduled\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := r.syslog(t.Context(), journalIn{Unit: "sshd.service"}, 10, path)
	if err != nil || !strings.Contains(out, "sshd[1]: started") || strings.Contains(out, "cron[2]") {
		t.Fatalf("literal unit: %q %v", out, err)
	}
	for _, unit := range []string{"ssh*", "ss?d", "ssh[ad].service"} {
		out, err := r.syslog(t.Context(), journalIn{Unit: unit}, 10, path)
		if out != "" || err == nil || !strings.Contains(err.Error(), "globs require journalctl") {
			t.Errorf("%s: %q %v", unit, out, err)
		}
	}
}
