package audit

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"github.com/seanmmitchell/gomcp/internal/privfs"
)

// Keep the coordination file in place so all processes lock the same inode.
func (s *Store) activityGate() (*flock.Flock, error) {
	path := filepath.Join(s.activityDir, ".sweep")
	if err := privfs.CheckFile(path); err != nil {
		return nil, err
	}
	return flock.New(path), nil
}

// Keep sweeps out from file creation through acquisition of the exclusive
// activity lock. Multiple workers can publish their activity concurrently.
func (s *Store) publishActivity(ctx context.Context, createAndLock func() error) error {
	if err := privfs.MkdirAll(s.activityDir); err != nil {
		return err
	}
	gate, err := s.activityGate()
	if err != nil {
		return err
	}
	// The receipt is already committed. A stalled sweep must not delay
	// dispatch past the audit deadline, even for a caller without one.
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if _, err := gate.TryRLockContext(ctx, 10*time.Millisecond); err != nil {
		return err
	}
	defer gate.Close()
	return createAndLock()
}

// sweepActivity is best effort. Bound startup work even after many crashes.
// Only files are candidates: a result retry can still finish its receipt.
func (s *Store) sweepActivity(ctx context.Context) {
	if s.activityDir == "" || privfs.CheckDir(s.activityDir) != nil {
		return
	}
	dir, err := os.Open(s.activityDir)
	if err != nil {
		return
	}
	defer dir.Close()
	s.sweepActivityDir(ctx, dir)
}

func (s *Store) sweepActivityDir(ctx context.Context, dir fs.ReadDirFile) {
	entries, err := dir.ReadDir(256)
	if err != nil {
		return
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	cutoff := time.Now().Add(-time.Minute)
	for _, entry := range entries {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		var pid int32
		var id, micros int64
		if _, err := fmt.Sscanf(entry.Name(), "%d-%d-%d.lock", &pid, &id, &micros); err != nil ||
			pid <= 0 || id <= 0 || micros <= 0 || micros >= cutoff.UnixMicro() ||
			entry.Name() != fmt.Sprintf("%d-%d-%d.lock", pid, id, micros) {
			continue
		}
		path := filepath.Join(s.activityDir, entry.Name())
		if !entry.Type().IsRegular() || privfs.CheckFile(path) != nil {
			continue
		}
		info, err := activityFileInfo(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || !info.ModTime().Before(cutoff) {
			continue
		}
		// A live or uncheckable PID could be a worker still starting, even
		// on a version which predates the publication gate.
		if alive, _, known := processInfo(int(pid)); known && !alive {
			s.removeAbandonedActivity(info)
		}
	}
}

func (s *Store) removeAbandonedActivity(candidate os.FileInfo) {
	gate, err := s.activityGate()
	if err != nil {
		return
	}
	if ok, err := gate.TryLock(); err != nil || !ok {
		return
	}
	defer gate.Close()
	path := filepath.Join(s.activityDir, candidate.Name())
	if privfs.CheckFile(path) != nil {
		return
	}
	// A shared probe never makes another observer report RUNNING. In
	// particular, a worker in a different PID namespace may own this file.
	probe := flock.New(path, flock.SetFlag(os.O_RDONLY))
	if ok, err := probe.TryRLock(); err != nil || !ok {
		return
	}
	held, err := probe.Stat()
	// Windows requires the handle to close before removal. Keep the gate
	// through the final identity check and unlink on every platform.
	if probe.Close() != nil || err != nil || !os.SameFile(candidate, held) {
		return
	}
	current, err := os.Lstat(path)
	if err == nil && os.SameFile(held, current) && current.Size() == 0 && current.ModTime().Equal(candidate.ModTime()) {
		_ = os.Remove(path)
	}
}
