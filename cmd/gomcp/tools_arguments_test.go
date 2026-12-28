package main

import (
	"strings"
	"testing"
)

func TestToolsPositionals(t *testing.T) {
	for _, args := range [][]string{{"tools", "--read-only", "bash"}, {"tools", "bash", "--read-only"}, {"tools", "--", "bash"}} {
		code, out, diag := runArgs(args...)
		if code != 2 || out != "" || !strings.Contains(diag, `unexpected argument "bash"`) {
			t.Errorf("%q: %d %q %q", args, code, out, diag)
		}
	}
}
