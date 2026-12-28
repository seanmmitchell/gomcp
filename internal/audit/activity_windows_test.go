package audit

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestActivityProbeAllowsWorkerCleanup(t *testing.T) {
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(privateDir(t), "audit.db")})
	row := toolCall{ID: 1}
	lock, err := st.lockCall(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseActivity(lock)
	probe, err := openActivityProbe(lock.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !st.hasActivityLock(row) {
		windows.CloseHandle(probe)
		t.Fatal("observer missed an active call")
	}
	releaseActivity(lock)
	windows.CloseHandle(probe)
	if _, err := os.Stat(lock.Path()); !os.IsNotExist(err) {
		t.Fatalf("completed call left its lock file: %v", err)
	}
}
