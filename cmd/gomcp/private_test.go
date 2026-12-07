package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A server without bash keeps its file tools out of the data directory and
// out of an audit database given with --audit-dsn: they hold what its
// audit_log withholds, written by a full-access gomcp of the same user.
func TestReadOnlyServeKeepsOutOfState(t *testing.T) {
	dir := privateDir(t)
	jobs := filepath.Join(dir, "jobs")
	if err := os.Mkdir(jobs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "1.log"), []byte("LEAK\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(privateDir(t), "audit.db")
	own := filepath.Join(t.TempDir(), "own.txt")
	if err := os.WriteFile(own, []byte("ours\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$")
	cmd.Env = append(os.Environ(), "GOMCP_AUDIT_LOG_DETAILS=", "GOMCP_TEST_HELPER_SERVE="+strings.Join([]string{"serve",
		"--read-only", "--data-dir", dir, "--audit-dsn", db, "--log-level", "error"}, "\n"))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	defer func() {
		stdin.Close()
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			t.Logf("gomcp stderr: %s", stderr.String())
		}
	}()
	replies := bufio.NewScanner(stdout)
	replies.Buffer(nil, 1<<20)
	type reply struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	id := 0
	send := func(method string, params any) reply {
		t.Helper()
		id++
		p, _ := json.Marshal(params)
		fmt.Fprintf(stdin, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, p)
		for replies.Scan() {
			var r reply
			if json.Unmarshal(replies.Bytes(), &r) == nil && r.ID == id {
				return r
			}
		}
		t.Fatalf("%s: no reply (%v)", method, replies.Err())
		return reply{}
	}
	send("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "e2e", "version": "1"}})
	io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	call := func(tool, path string) (string, bool) {
		t.Helper()
		r := send("tools/call", map[string]any{"name": tool, "arguments": map[string]any{"path": path}})
		var text strings.Builder
		for _, c := range r.Result.Content {
			text.WriteString(c.Text)
		}
		return text.String(), r.Result.IsError
	}

	for _, path := range []string{filepath.Join(jobs, "1.log"), db, db + "-wal"} {
		for _, tool := range []string{"read_file", "file_info"} {
			if text, isErr := call(tool, path); !isErr || !strings.Contains(text, "private state") {
				t.Errorf("%s %s = %q (error %v), want it refused as gomcp's private state", tool, path, text, isErr)
			}
		}
	}
	if text, isErr := call("read_file", own); isErr || text != "ours\n" {
		t.Errorf("read_file %s = %q (error %v)", own, text, isErr)
	}
}
