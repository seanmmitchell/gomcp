package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

// stubCallSocket replaces the systemd probes for the duration of a test. A
// host map holds the systemctl output per unit; checksum is the answer the
// hash check gives.
func stubCallSocket(t *testing.T, host map[string]string, checksum bool) {
	t.Helper()
	oldProps, oldSum := unitProperties, checksumOK
	unitProperties = func(_ context.Context, name string) (string, error) {
		out, ok := host[name]
		if !ok {
			return "", errors.New("no such unit")
		}
		return out, nil
	}
	checksumOK = func(context.Context) bool { return checksum }
	t.Cleanup(func() { unitProperties, checksumOK = oldProps, oldSum })
}

// A modified unit must keep the transport's worker in the same control group.
func TestCallSocketOtherSettingsIsRecoverable(t *testing.T) {
	names := []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"}

	// unit renders one systemctl property block for the named unit.
	unit := func(name string, dropin bool) string {
		drop := ""
		if dropin {
			drop = "/etc/systemd/system/" + name + ".d/x.conf"
		}
		return "FragmentPath=/etc/systemd/system/" + name + "\nDropInPaths=" + drop + "\nNeedDaemonReload=no\n"
	}
	stock := func() map[string]string {
		host := map[string]string{}
		for _, n := range names {
			host[n] = unit(n, false)
		}
		return host
	}

	// which is the index of the unit that carries the drop-in, -1 for none.
	cases := []struct {
		name   string
		which  int
		verify bool
		want   string
	}{
		{name: "stock units keep the socket", which: -1, verify: true, want: "/run/gomcp-calls/worker.sock"},
		{name: "drop-in on the front falls back", which: 0, verify: true},
		{name: "drop-in on the worker falls back", which: 1, verify: true},
		{name: "drop-in on the socket falls back", which: 2, verify: true},
		{name: "stale checksum falls back", which: -1},
		{name: "systemd unavailable falls back", which: -2, verify: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host := stock()
			if c.which >= 0 {
				host[names[c.which]] = unit(names[c.which], true)
			}
			if c.which == -2 {
				host = map[string]string{}
			}
			stubCallSocket(t, host, c.verify)
			got, err := callSocket(t.Context(), "auto")
			if got != c.want {
				t.Errorf("callSocket = %q, want %q", got, c.want)
			}
			if c.want == "" && !errors.Is(err, errOtherSettings) {
				t.Errorf("fallback error = %v, want errOtherSettings", err)
			}
			if c.want != "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// An explicit setting is returned as-is without probing systemd at all.
func TestCallSocketExplicitSetting(t *testing.T) {
	old := unitProperties
	t.Cleanup(func() { unitProperties = old })
	unitProperties = func(context.Context, string) (string, error) {
		t.Fatal("systemd must not be probed for an explicit setting")
		return "", nil
	}
	got, err := callSocket(t.Context(), "/run/custom.sock")
	if got != "/run/custom.sock" || err != nil {
		t.Fatalf("callSocket = %q, %v", got, err)
	}
}

// stockUnit reads systemctl's property output; a drop-in path, another
// fragment or a pending daemon reload all mean "not stock".
func TestStockUnit(t *testing.T) {
	const frag = "/etc/systemd/system/gomcp.service"
	ok := "FragmentPath=" + frag + "\nDropInPaths=\nNeedDaemonReload=no\n"
	if !stockUnit(ok, frag) {
		t.Error("stock properties rejected")
	}
	cases := map[string]string{
		"drop-in":       "FragmentPath=" + frag + "\nDropInPaths=/x/y.conf\nNeedDaemonReload=no\n",
		"other file":    "FragmentPath=/etc/systemd/system/other.service\nDropInPaths=\nNeedDaemonReload=no\n",
		"needs reload":  "FragmentPath=" + frag + "\nDropInPaths=\nNeedDaemonReload=yes\n",
		"missing props": "",
	}
	for name, props := range cases {
		if stockUnit(props, frag) {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCallServiceRejectsUnverifiedUnits(t *testing.T) {
	stubCallSocket(t, nil, false)
	t.Setenv("GOMCP_CALL_SOCKET", "auto")
	code, _, diag := runArgs("call-service", "--data-dir", privateDir(t))
	if code != 1 || !strings.Contains(diag, "explicit configuration of both call units") || strings.Contains(diag, "using same-unit") {
		t.Fatalf("unverified service: %d %q", code, diag)
	}
}

func TestCallWorkerStartsPrivate(t *testing.T) {
	stubCallSocket(t, nil, false)
	var logs bytes.Buffer
	cfg := tools.Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	client := newCallClient(t.Context(), cfg, state{}, "auto", slog.LevelError)
	defer client.close()
	if client.socket != "" || !strings.Contains(logs.String(), "using same-unit") {
		t.Fatalf("custom startup: socket %q, log %s", client.socket, logs.String())
	}
}

func TestCallWorkerRechecksUnits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	host := make(map[string]string)
	for _, unit := range []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"} {
		host[unit] = "FragmentPath=" + unitRoot + unit + "\nDropInPaths=\nNeedDaemonReload=no\n"
	}
	stubCallSocket(t, host, true)
	var logs bytes.Buffer
	cfg := tools.Config{DataDir: privateDir(t), Transport: "stdio", Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	settings := state{dataDir: cfg.DataDir, auditDB: "sqlite", auditMigrate: true}
	store, err := openAudit(ctx, settings, 1024, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg.Audit, cfg.AuditRequired = store, true
	client := newCallClient(ctx, cfg, settings, "auto", slog.LevelError)
	defer client.close()
	if client.socket != "auto" {
		t.Fatalf("stock units lost automatic selection: %q", client.socket)
	}

	// A drop-in arrives after startup. Each new stream must use a child
	// and send it the local configuration before the first invocation.
	host["gomcp-calls.service"] += "DropInPaths=/etc/systemd/system/gomcp-calls.service.d/local.conf\n"
	args, err := json.Marshal(map[string]string{"path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		logs.Reset()
		_, err := client.run(ctx, tools.Invocation{Tool: "list_directory", Arguments: args})
		if err != nil || !strings.Contains(logs.String(), "using same-unit") {
			t.Fatalf("connection %d: %v, %s", attempt, err, logs.String())
		}
		rows, err := store.Query(ctx, tools.AuditQuery{Tool: "list_directory"})
		if err != nil || len(rows) != attempt+1 || !rows[0].OK {
			t.Fatalf("connection %d: receipts %+v, %v", attempt, rows, err)
		}
		if attempt == 0 {
			client.mu.Lock()
			stream := client.stream
			client.mu.Unlock()
			if stream == nil {
				t.Fatal("missing stream")
			}
			stream.conn.Close()
			untilRestart(t, func() bool {
				client.mu.Lock()
				defer client.mu.Unlock()
				return client.stream == nil
			})
		}
	}
}
