package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connect starts a server with cfg's tools and returns a client session.
func connect(t *testing.T, cfg Config) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	if cfg.TmuxSocket == "" {
		cfg.TmuxSocket = fmt.Sprintf("gomcp-test-%d", time.Now().UnixNano())
		if cfg.JobBackend != "pipe" {
			killTmuxServer(t, cfg.TmuxSocket)
		}
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	if _, err := Register(srv, cfg); err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); ss.Close() })
	return cs
}

// call invokes a tool and returns its text and whether it was an error.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func ok(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	out, isErr := call(t, cs, name, args)
	if isErr {
		t.Fatalf("%s(%v) failed: %s", name, args, out)
	}
	return out
}

func fails(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, want string) {
	t.Helper()
	out, isErr := call(t, cs, name, args)
	if !isErr || !strings.Contains(out, want) {
		t.Fatalf("%s(%v) = %q (error %v), want an error containing %q", name, args, out, isErr, want)
	}
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("output lacks %q:\n%s", w, got)
		}
	}
}

func TestToolList(t *testing.T) {
	cs := connect(t, Config{Audit: &memAudit{}})
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" || tool.Annotations == nil {
			t.Errorf("%s lacks a description or annotations", tool.Name)
		}
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint == slices.Contains(Mutating, tool.Name) {
			t.Errorf("%s: readOnlyHint %v is wrong", tool.Name, tool.Annotations.ReadOnlyHint)
		}
	}
	slices.Sort(names)
	// The session tools are for stateful mode (see TestSessionToolsPerMode).
	want := slices.DeleteFunc(slices.Clone(Names), func(n string) bool { return strings.HasPrefix(n, "session_") })
	slices.Sort(want)
	if !slices.Equal(names, want) || len(names) != 20 {
		t.Fatalf("tools = %v, want the 20 %v", names, want)
	}

	// Without an audit store there is no audit_log.
	res, err = connect(t, Config{}).ListTools(context.Background(), nil)
	if err != nil || len(res.Tools) != 19 {
		t.Fatalf("without audit: %d tools (%v), want 19", len(res.Tools), err)
	}

	// Read-only drops bash, the job tools and the file writers.
	ro := connect(t, Config{ReadOnly: true, Disabled: []string{"journal"}, Audit: &memAudit{}})
	res, err = ro.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 12 {
		t.Fatalf("read-only without journal: %d tools, want 12", len(res.Tools))
	}
	for _, tool := range res.Tools {
		if slices.Contains(Mutating, tool.Name) || strings.HasPrefix(tool.Name, "job_") || tool.Name == "journal" {
			t.Fatalf("%s should be disabled", tool.Name)
		}
	}

	if _, err := Register(nil, Config{Disabled: []string{"nope"}}); err == nil {
		t.Fatal("an unknown disabled tool was accepted")
	}
	if _, err := Register(nil, Config{JobBackend: "screen"}); err == nil {
		t.Fatal("an unknown job backend was accepted")
	}
}

func TestFileTools(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "notes.txt")

	contains(t, ok(t, cs, "write_file", map[string]any{"path": path, "content": "alpha\nbeta\ngamma\n"}), "wrote 17 bytes")
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "delta\n", "append": true})
	if got := ok(t, cs, "read_file", map[string]any{"path": path}); got != "alpha\nbeta\ngamma\ndelta\n" {
		t.Fatalf("read_file = %q", got)
	}
	got := ok(t, cs, "read_file", map[string]any{"path": path, "offset": 2, "limit": 2})
	if got != "beta\ngamma\n[lines 2-3 of 4; next offset 4]" {
		t.Fatalf("paged read_file = %q", got)
	}
	fails(t, cs, "read_file", map[string]any{"path": path, "offset": 9}, "past the end")
	fails(t, cs, "read_file", map[string]any{"path": dir}, "is a directory")

	dry := ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "beta", "new_text": "BETA", "dry_run": true})
	contains(t, dry, "dry run, nothing written", "@@ -1,4 +1,4 @@", "-beta\n+BETA", " alpha\n")
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "beta") {
		t.Fatal("dry run changed the file")
	}
	contains(t, ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "beta", "new_text": "BETA"}), "replaced 1 occurrence", "line 2", "-beta\n+BETA")
	fails(t, cs, "edit_file", map[string]any{"path": path, "old_text": "nothere", "new_text": "x"}, "not found")
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "a a a\n"})
	fails(t, cs, "edit_file", map[string]any{"path": path, "old_text": "a", "new_text": "b"}, "occurs 3 times")
	contains(t, ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "a", "new_text": "b", "replace_all": true}), "replaced 3 occurrences", "-a a a\n+b b b")
	if b, _ := os.ReadFile(path); string(b) != "b b b\n" {
		t.Fatalf("after replace_all: %q", b)
	}

	// CRLF files match LF old_text and keep their line endings.
	crlf := filepath.Join(dir, "win.txt")
	os.WriteFile(crlf, []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	ok(t, cs, "edit_file", map[string]any{"path": crlf, "old_text": "one\ntwo", "new_text": "1\n2"})
	if b, _ := os.ReadFile(crlf); string(b) != "1\r\n2\r\nthree\r\n" {
		t.Fatalf("CRLF edit: %q", b)
	}

	bin := filepath.Join(dir, "blob.bin")
	os.WriteFile(bin, []byte{0x7f, 'E', 'L', 'F', 0, 1, 2}, 0o755)
	fails(t, cs, "read_file", map[string]any{"path": bin}, "looks binary")
	contains(t, ok(t, cs, "file_info", map[string]any{"path": bin}), "type:", "file", "binary", "7 bytes")
	contains(t, ok(t, cs, "file_info", map[string]any{"path": crlf}), "text, 3 lines")
	contains(t, ok(t, cs, "file_info", map[string]any{"path": dir}), "directory", "entries:")

	ls := ok(t, cs, "list_directory", map[string]any{"path": dir})
	contains(t, ls, "sub/", "win.txt", "blob.bin", "3 entries")
	os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0o644)
	contains(t, ok(t, cs, "list_directory", map[string]any{"path": dir}), "1 hidden not shown")
	contains(t, ok(t, cs, "list_directory", map[string]any{"path": dir, "all": true}), ".hidden")
}

func TestFileListingEscapes(t *testing.T) {
	chars, shown := "\u2028", `\u2028`
	if runtime.GOOS != "windows" {
		chars += "\n\t\r\x1b"
		shown += `\n\t\r\x1b`
	}
	base := t.TempDir()
	dir := filepath.Join(base, "dir"+chars+"end")
	name := "file" + chars + "end"
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("one\t\xffmatch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{})
	shownDir := filepath.Join(base, "dir"+shown+"end")
	shownName := "file" + shown + "end"
	shownPath := filepath.Join(shownDir, shownName)
	list := ok(t, cs, "list_directory", map[string]any{"path": dir})
	contains(t, list, shownDir+": 1 entries", "  "+shownName+"\n")
	found := ok(t, cs, "find_files", map[string]any{"path": base, "name": name})
	contains(t, found, shownPath+"\n[1 found]")
	matched := ok(t, cs, "search_text", map[string]any{"path": dir, "pattern": "match"})
	contains(t, matched, shownPath+":1: one\t\ufffdmatch\n")
	info := ok(t, cs, "file_info", map[string]any{"path": filepath.Join(dir, name)})
	contains(t, info, shownPath+"\n")

	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		if err := os.Symlink(name, link); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create symlink: %v", err)
			}
			t.Fatal(err)
		}
		list := ok(t, cs, "list_directory", map[string]any{"path": dir})
		contains(t, list, "  link -> "+shownName+"\n")
		info := ok(t, cs, "file_info", map[string]any{"path": link})
		// Resolving the link can expand a short Windows temp path or follow
		// a symlink in the temp directory itself.
		resolvedBase, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatal(err)
		}
		shownResolved := filepath.Join(resolvedBase, "dir"+shown+"end", shownName)
		contains(t, info, "target:   "+shownName+"\n", "resolves: "+shownResolved+"\n")
	})
}

func TestSearchTools(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	for name, body := range map[string]string{
		"a/app.conf":    "port = 8080\nhost = example\n",
		"a/b/db.conf":   "PORT=5432\n",
		"a/b/c/x.txt":   "nothing\n",
		"bin/tool.bin":  "port\x00binary",
		"README.md":     "see port docs\n",
		"a/b/c/d/e.cfg": "deep\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}

	got := ok(t, cs, "find_files", map[string]any{"path": dir, "name": "*.conf"})
	contains(t, got, "app.conf", "db.conf", "[2 found]")
	got = ok(t, cs, "find_files", map[string]any{"path": dir, "type": "dir", "max_depth": 1})
	contains(t, got, "a"+string(filepath.Separator)+"\n", "bin"+string(filepath.Separator)+"\n", "[2 found]")
	got = ok(t, cs, "find_files", map[string]any{"path": dir, "name": "*.CONF", "ignore_case": true, "limit": 1})
	contains(t, got, "stopped at 1 results")
	fails(t, cs, "find_files", map[string]any{"path": dir, "type": "socket"}, "type must be")

	got = ok(t, cs, "search_text", map[string]any{"path": dir, "pattern": "port"})
	contains(t, got, "app.conf:1: port = 8080", "README.md:1: see port docs", "2 matches in 2 files", "1 binary")
	got = ok(t, cs, "search_text", map[string]any{"path": dir, "pattern": "port", "ignore_case": true, "glob": "*.conf"})
	contains(t, got, "db.conf:1: PORT=5432", "2 matches in 2 files")
	got = ok(t, cs, "search_text", map[string]any{"path": filepath.Join(dir, "a", "app.conf"), "pattern": "host = ", "literal": true})
	contains(t, got, "app.conf:2: host = example")
	fails(t, cs, "search_text", map[string]any{"path": dir, "pattern": "("}, "bad pattern")
}

func TestBash(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	cs := connect(t, Config{})
	dir := t.TempDir()
	got := ok(t, cs, "bash", map[string]any{"command": "echo out; echo err >&2; exit 3"})
	contains(t, got, "out\n", "err\n", "[exit code 3]")
	got = ok(t, cs, "bash", map[string]any{"command": "pwd", "cwd": dir})
	contains(t, got, filepath.Base(dir), "[exit code 0]")
	fails(t, cs, "bash", map[string]any{"command": "  "}, "empty")

	big := ok(t, connect(t, Config{MaxOutput: 1000}), "bash", map[string]any{"command": "for i in $(seq 1 2000); do echo line$i; done"})
	contains(t, big, "line1\n", "line2000\n", "bytes elided")
	if len(big) > 1200 {
		t.Fatalf("output not clipped: %d bytes", len(big))
	}
}

// stubBashAsRoot makes the bash tool registered next behave as if gomcp
// ran as root or not.
func stubBashAsRoot(t *testing.T, root bool) {
	old := bashAsRoot
	bashAsRoot = func() bool { return root }
	t.Cleanup(func() { bashAsRoot = old })
}

func TestBashTimeoutKillsGroup(t *testing.T) {
	if runtime.GOOS == "windows" || !have("bash") {
		t.Skip("needs bash and process groups")
	}
	for _, root := range []bool{false, true} {
		t.Run(fmt.Sprintf("root=%v", root), func(t *testing.T) {
			stubBashAsRoot(t, root)
			cs := connect(t, Config{})
			start := time.Now()
			got := ok(t, cs, "bash", map[string]any{"command": "sleep 30 & sleep 30; echo never", "timeout": 1})
			contains(t, got, "[stopped after 1s timeout")
			// Stopped, not killed: unless gomcp is root, a root process
			// that sudo started may outlive the stop.
			if note := strings.Contains(got, "root processes started with sudo may still be running"); note == root {
				t.Errorf("the reply notes root processes: %v:\n%s", note, got)
			}
			if el := time.Since(start); el > 10*time.Second {
				t.Fatalf("timeout took %s", el)
			}
		})
	}
}

// The bash description says root processes may outlive a timeout only when
// gomcp is not root: as root, its signals reach them too.
func TestBashRootCaveat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals on Windows")
	}
	for _, root := range []bool{false, true} {
		t.Run(fmt.Sprintf("root=%v", root), func(t *testing.T) {
			stubBashAsRoot(t, root)
			desc := toolDescription(t, connect(t, Config{}), "bash")
			contains(t, desc, "gets SIGTERM, then SIGKILL 2s later")
			if caveat := strings.Contains(desc, "Root processes get neither"); caveat == root {
				t.Errorf("the description has the root caveat: %v:\n%s", caveat, desc)
			}
			if advice := strings.Contains(desc, "sudo timeout -k"); advice && root {
				t.Errorf("as root, the description advises sudo timeout:\n%s", desc)
			}
		})
	}
}

func TestHostTools(t *testing.T) {
	cs := connect(t, Config{})
	contains(t, ok(t, cs, "guest_health", nil), "status:", "host:", "user:", "server:")
	contains(t, ok(t, cs, "network_info", map[string]any{"sockets": "none"}), "hostname:", "== interfaces ==")
	fails(t, cs, "network_info", map[string]any{"sockets": "some"}, "sockets must be")
	if runtime.GOOS != "windows" {
		contains(t, ok(t, cs, "list_processes", map[string]any{"limit": 5}), "PID", "COMMAND", "processes, sorted by cpu")
		fails(t, cs, "list_processes", map[string]any{"sort": "size"}, "sort must be")
	}
	fails(t, cs, "service_status", map[string]any{"name": "--help"}, "not a valid unit name")
	fails(t, cs, "journal", map[string]any{"priority": "loud"}, "priority")
}

func TestCapWriter(t *testing.T) {
	w := newCapWriter(10)
	w.Write([]byte("0123"))
	if w.String() != "0123" {
		t.Fatalf("short = %q", w.String())
	}
	w.Write([]byte("456789"))
	if w.String() != "0123456789" {
		t.Fatalf("exact = %q", w.String())
	}
	for range 100 {
		w.Write([]byte("xxxxxxxxxx"))
	}
	w.Write([]byte("ABCDE"))
	got := w.String()
	if !strings.HasPrefix(got, "01234") || !strings.HasSuffix(got, "ABCDE") || !strings.Contains(got, "[1005 bytes elided]") {
		t.Fatalf("long = %q", got)
	}
	if c := clip(strings.Repeat("é", 50), 21); !strings.HasPrefix(c, "ééééé\n") || !strings.Contains(c, "[80 bytes elided]") {
		t.Fatalf("clip = %q", c)
	}
}

func TestParsers(t *testing.T) {
	f, rest := fieldsN("  1  2 user  0.5 1.0 1234 01:02 /usr/bin/thing --flag  x", 7)
	if len(f) != 7 || f[2] != "user" || rest != "/usr/bin/thing --flag  x" {
		t.Fatalf("fieldsN = %q, %q", f, rest)
	}
	for in, want := range map[string]int64{"05": 5, "01:02": 62, "01:00:00": 3600, "2-00:00:01": 172801} {
		if got := etimeSeconds(in); got != want {
			t.Errorf("etimeSeconds(%q) = %d, want %d", in, got, want)
		}
	}
	dpkg := packageManagers[0].parse
	if p, ok := dpkg("ii \tnmap\t7.95+dfsg-1"); !ok || p.name != "nmap" || p.version != "7.95+dfsg-1" {
		t.Errorf("dpkg parse = %v %v", p, ok)
	}
	if _, ok := dpkg("rc \told\t1.0"); ok {
		t.Error("dpkg parse accepted a removed package")
	}
	apk := packageManagers[3].parse
	if p, _ := apk("musl-utils-1.2.5-r0"); p.name != "musl-utils" || p.version != "1.2.5-r0" {
		t.Errorf("apk parse = %v", p)
	}
	if !unitName.MatchString("getty@tty1.service") || unitName.MatchString("-x") || unitName.MatchString("a b") {
		t.Error("unitName accepts the wrong names")
	}
}

func TestExpandPath(t *testing.T) {
	h := home()
	for in, want := range map[string]string{
		"":         h,
		"~":        h,
		"~/x/y":    filepath.Join(h, "x", "y"),
		"rel/file": filepath.Join(h, "rel", "file"),
	} {
		if got := expandPath(in); got != want {
			t.Errorf("expandPath(%q) = %q, want %q", in, got, want)
		}
	}
	abs := filepath.Join(t.TempDir(), "f")
	if got := expandPath(abs); got != abs {
		t.Errorf("expandPath(%q) = %q", abs, got)
	}
}

func TestInstructions(t *testing.T) {
	h := Host{Hostname: "box", OS: "Kali GNU/Linux Rolling", Arch: "amd64", CPUs: 4, MemTotal: 16 << 30, User: "localadmin", Sudo: "passwordless", Home: "/home/localadmin"}
	got := Instructions(h, Config{Shell: []string{"bash", "-lc"}}, "Ollama is at 10.0.0.4.")
	contains(t, got, "box (Kali GNU/Linux Rolling, amd64, 4 vCPU, 16GB RAM)", "passwordless sudo", "`bash -lc`", "/home/localadmin", "Ollama is at 10.0.0.4.")
	contains(t, Instructions(h, Config{ReadOnly: true}, ""), "read-only", "wait_for")
	contains(t, Instructions(h, Config{Audit: &memAudit{}}, ""), "Prefer bash background: true", "background_on_timeout", "wait_for timeout leaves the job running", "audit_log")
}

// Parallel use is the biggest lever on wall-clock time, and it is easy to
// lose from the text: keep it stated, and stated as its own rule.
func TestInstructionsAskForParallelWork(t *testing.T) {
	h := Host{Hostname: "box", Home: "/home/localadmin"}
	for _, cfg := range []Config{{Shell: []string{"bash", "-lc"}}, {ReadOnly: true}} {
		got := Instructions(h, cfg, "")
		contains(t, got, "Work in parallel where the work allows it", "issued together rather than one after another",
			"with & and wait", "instead of idling")
	}
	// The dedicated-tool suffix carries the same idea, and only appears when a
	// job can actually be read back.
	cfg := statefulConfig(t)
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	catalog, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var suffixed int
	for _, tool := range catalog.Tools {
		if tool.Name == "job_output" || tool.Name == "bash" {
			continue
		}
		if strings.Contains(tool.Description, "issue them in parallel") {
			suffixed++
		}
	}
	if suffixed == 0 {
		t.Fatal("no dedicated tool carries the parallel hint")
	}
}
