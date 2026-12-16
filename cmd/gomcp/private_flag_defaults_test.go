package main

import (
	"strings"
	"testing"
)

func TestPrivateFlagDefaults(t *testing.T) {
	t.Setenv("GOMCP_TOKEN", "example-value-one")
	t.Setenv("GOMCP_AUDIT_DSN", "example-value-two")
	for _, cmd := range [][]string{{"serve"}, {"tools"}, {"audit"}, {"audit", "migrate"}, {"call-service"}} {
		for _, flag := range []string{"-h", "--unknown-option"} {
			_, out, diag := runArgs(append(cmd, flag)...)
			if strings.Contains(out+diag, "example-value-") || !strings.Contains(diag, "GOMCP_AUDIT_DSN") {
				t.Errorf("%v %s: unsafe or missing usage", cmd, flag)
			}
		}
	}
}
