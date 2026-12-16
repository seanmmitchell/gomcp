package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// stubCallSocket replaces the systemd probes for the duration of a test. A
// host map holds the systemctl output per unit; checksum is the answer the
// hash check gives.
func stubCallSocket(t *testing.T, host map[string]string, checksum bool) {
	t.Helper()
	oldProps, oldSum, oldRoot := unitProperties, checksumOK, unitRoot
	unitProperties = func(_ context.Context, name string) (string, error) {
		out, ok := host[name]
		if !ok {
			return "", errors.New("no such unit")
		}
		return out, nil
	}
	checksumOK = func(context.Context) bool { return checksum }
	unitRoot = "/etc/systemd/system/"
	t.Cleanup(func() { unitProperties, checksumOK, unitRoot = oldProps, oldSum, oldRoot })
}

// A site that adds a drop-in to either call unit (a KillMode, a Slice,
// resource limits) is no longer "stock". That must degrade to same-unit
// workers rather than refusing to start: a refusal is invisible from the
// client, which only sees a dead socket, and takes down bash, the file tools
// and every host tool except guest_health.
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
			got, err := callSocket(context.Background(), "auto", slog.New(slog.DiscardHandler))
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
	unitProperties = func(context.Context, string) (string, error) {
		t.Fatal("systemd must not be probed for an explicit setting")
		return "", nil
	}
	got, err := callSocket(context.Background(), "/run/custom.sock", slog.New(slog.DiscardHandler))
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
	if !strings.Contains(ok, frag) {
		t.Fatal("fixture lost the fragment path")
	}
}
