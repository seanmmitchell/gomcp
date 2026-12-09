//go:build !windows

package audit

import (
	"os"

	"github.com/gofrs/flock"
)

func activityFileLocked(path string) bool {
	probe := flock.New(path, flock.SetFlag(os.O_RDONLY))
	free, err := probe.TryRLock()
	defer probe.Close()
	return err == nil && !free
}
