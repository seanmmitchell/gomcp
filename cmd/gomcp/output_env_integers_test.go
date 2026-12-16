package main

import (
	"strings"
	"testing"
)

func TestOutputEnvironment(t *testing.T) {
	for name, flag := range map[string]string{"GOMCP_AUDIT_OUTPUT": "--audit-output", "GOMCP_MAX_OUTPUT": "--max-output"} {
		t.Run(name, func(t *testing.T) {
			for _, bad := range []string{"64k", "0 # comment", "99999999999999999999999999"} {
				t.Setenv(name, bad)
				for _, cmd := range []string{"serve", "tools"} {
					if code, diag := runCancelled(cmd, "--audit-db=off", "--data-dir", t.TempDir()); code != 1 || !strings.Contains(diag, name) {
						t.Errorf("%s: %d %q", cmd, code, diag)
					}
				}
				if code, _, diag := runArgs("tools", flag, "1024"); code != 0 {
					t.Errorf("explicit flag: %s", diag)
				}
			}
		})
	}
}
