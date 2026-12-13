package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeShellStopChildren(t *testing.T) {
	// Each shell exits while a child still owns the output pipe.
	for _, tc := range []struct {
		name    string
		shell   []string
		command string
		timeout int
	}{
		{"cmd-timeout", []string{"cmd.exe", "/d", "/c"}, "start /b cmd.exe /c child.cmd", 1},
		{"powershell-stop", []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command"}, "Start-Process -FilePath cmd.exe -NoNewWindow -ArgumentList '/c child.cmd'", 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			const script = "@echo ready > started\r\n@powershell.exe -NoProfile -Command Start-Sleep -Milliseconds 1500\r\n@echo late > marker\r\n"
			if err := os.WriteFile(filepath.Join(dir, "child.cmd"), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			checkChildStopped(t, dir, tc.shell, tc.command, tc.timeout)
		})
	}
}

func TestNativeShellSessionEnv(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.Shell = []string{"cmd.exe", "/d", "/c"}
	cs := connect(t, cfg)
	id := startSession(t, cs, "native environment")
	out := ok(t, cs, "bash", map[string]any{"session": id, "command": "echo %GOMCP_SESSION%"})
	contains(t, out, id, "[exit code 0]")
}
