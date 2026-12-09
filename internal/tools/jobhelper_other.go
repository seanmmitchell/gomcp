//go:build !unix

package tools

import (
	"os/exec"
	"time"
)

// On platforms without POSIX process groups helper cancellation uses the
// ordinary process-tree termination path.
func stopJobHelper(cmd *exec.Cmd, grace time.Duration) (func(), error) {
	return stopProcessGroup(cmd, grace)
}
