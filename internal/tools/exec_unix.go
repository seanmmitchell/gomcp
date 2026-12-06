//go:build unix

package tools

import (
	"os/exec"
	"os/user"
	"syscall"
)

// setProcessGroup starts the command in a new process group, so a timeout
// can kill everything it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	// The group id is the leader's pid.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}

// owner returns "user:group" for a file's Sys() value, or "" if unknown.
func owner(sys any) string {
	st, ok := sys.(*syscall.Stat_t)
	if !ok {
		return ""
	}
	uid, gid := itoa(uint64(st.Uid)), itoa(uint64(st.Gid))
	u, g := uid, gid
	if x, err := user.LookupId(uid); err == nil {
		u = x.Username
	}
	if x, err := user.LookupGroupId(gid); err == nil {
		g = x.Name
	}
	return u + ":" + g
}

func isRoot() bool { return syscall.Geteuid() == 0 }
