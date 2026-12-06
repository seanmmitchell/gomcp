//go:build unix

package tools

import (
	"fmt"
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

var signalNumbers = map[string]syscall.Signal{
	"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL, "HUP": syscall.SIGHUP,
	"QUIT": syscall.SIGQUIT, "USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
}

// signalGroup sends sig (a name such as TERM) to the process group led by
// pid, falling back to the process alone.
func signalGroup(pid int, sig string) error {
	s, ok := signalNumbers[sig]
	if !ok {
		return fmt.Errorf("unknown signal %s", sig)
	}
	if pid <= 0 {
		return fmt.Errorf("no process id recorded")
	}
	if err := syscall.Kill(-pid, s); err != nil {
		return syscall.Kill(pid, s)
	}
	return nil
}

// processAlive reports whether pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
