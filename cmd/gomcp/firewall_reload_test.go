package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirewallReload(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs a POSIX shell")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "systemd", "nftables-gomcp.conf"))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Exec") {
			continue
		}
		_, script, ok := strings.Cut(line, `/bin/sh -c "`)
		if !ok {
			t.Fatalf("unexpected hook %q", line)
		}
		script = strings.ReplaceAll(strings.TrimSuffix(script, `"`), `\"`, `"`)
		count++
		for _, status := range []string{"0", "1"} {
			cmd := exec.Command(sh, "-c", `nft(){ cat; return "$RESULT"; }
systemctl(){ echo "called $*"; }
`+script)
			cmd.Env = append(os.Environ(), "RESULT="+status)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "table inet gomcp {}\ndelete table inet gomcp\ninclude \"/etc/gomcp/gomcp.nft\"") || strings.Contains(string(out), "called --no-block stop gomcp.service") != (status == "1") {
				t.Errorf("%s: %q %v", status, out, err)
			}
		}
	}
	if count != 2 {
		t.Fatalf("tested %d hooks", count)
	}
}
