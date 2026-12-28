//go:build unix

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A shell reports 128 plus the signal number. Keep the wait status too:
// a process can voluntarily exit with the very same code.
func commandExit(state *os.ProcessState) (code, signal int) {
	if state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sig := int(ws.Signal())
			return 128 + sig, sig
		}
	}
	return state.ExitCode(), 0
}

func exitSignalName(sig int) string {
	if name := unix.SignalName(syscall.Signal(sig)); name != "" {
		return name
	}
	return fmt.Sprintf("signal %d", sig)
}

// setProcessGroup starts the command in a new process group, so a timeout
// can kill everything it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// A native worker runs one helper at a time in its own job group. On a
// helper-local deadline, let the worker survive to report the error. Wait
// bounds the direct child's grace period; before starting the next helper,
// clean up descendants that kept running after the direct child exited.
func stopJobHelper(cmd *exec.Cmd, _ time.Duration) (release func(), err error) {
	err = cmd.Process.Signal(syscall.SIGTERM)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), killGrace)
		defer cancel()
		leader := os.Getpid()
		members, _ := groupMembers(ctx, leader)
		for _, pid := range members {
			if pid == leader {
				continue
			}
			p, err := os.FindProcess(pid)
			if err != nil {
				continue
			}
			// A process listed earlier may have exited or left the job.
			if pgid, err := unix.Getpgid(pid); err == nil && pgid == leader {
				_ = p.Kill()
			}
			_ = p.Release()
		}
	}, err
}

// stopProcessGroup stops the command and the rest of its process group:
// SIGTERM now, and SIGKILL to whatever is left after grace. SIGTERM comes
// first because sudo passes it on to the command it runs as root, which
// the server cannot signal: a SIGKILL would end sudo alone and leave that
// command running. release, called once the command has been waited for,
// drops the pending SIGKILL if the group is gone, as its id may then be
// reused.
func stopProcessGroup(cmd *exec.Cmd, grace time.Duration) (release func(), err error) {
	if cmd.Process == nil {
		return func() {}, nil
	}
	pgid := cmd.Process.Pid // the group id is the leader's pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return func() {}, cmd.Process.Kill()
	}
	kill := time.AfterFunc(grace, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	return func() {
		if syscall.Kill(-pgid, 0) == syscall.ESRCH {
			kill.Stop()
		}
	}, nil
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

// After the leader exits, a bare numeric group ID is insufficient to
// authorize a peer signal. Record surviving members while the pipe is held.
func drainIdentity(ctx context.Context, j jobMeta) []byte {
	if !groupAlive(j.PID) || processAlive(j.PID) {
		return nil
	}
	pids, err := groupMembers(ctx, j.PID)
	if err != nil {
		return nil
	}
	members := make(map[int]string)
	for _, pid := range pids {
		if id, ok := processStartID(pid); ok {
			members[pid] = id
		}
	}
	if len(members) == 0 {
		return nil
	}
	data, _ := json.Marshal(members)
	return data
}

func signalDrain(j jobMeta, proof []byte, sig string) error {
	var members map[int]string
	s, ok := signalNumbers[sig]
	if ok && j.PID > 0 && !processAlive(j.PID) && json.Unmarshal(proof, &members) == nil {
		for pid, start := range members {
			if id, ok := processStartID(pid); ok && start == id {
				if pgid, err := unix.Getpgid(pid); err == nil && pgid == j.PID {
					// Never fall back to the reaped PID.
					return syscall.Kill(-j.PID, s)
				}
			}
		}
	}
	return errors.New("cannot verify the draining process group")
}

// groupAlive reports whether the process group pgid still has a member:
// one that outlived the group's leader (a tmux job's shell) is still the
// job.
func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || err == syscall.EPERM
}

// processAlive reports whether pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// processStartID identifies the process with this pid by its start time,
// so a pid reused by another program is not mistaken for the original.
// ok is false when it cannot be read (no such process, no /proc, no ps).
func processStartID(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return "", false
		}
		// The command name in parentheses may hold spaces; the fields
		// after it start with the state (field 3). starttime is field 22.
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			return "", false
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) < 20 {
			return "", false
		}
		// starttime counts clock ticks since boot, and job records outlive
		// a reboot: qualify it with the boot, so a process of a later boot
		// that reuses the PID at the same tick is not taken for the job.
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(boot)) + ":" + f[19], true
	}
	// lstart is printed in the local time zone and language: pin both, so
	// every gomcp process (service, SSH sessions) gets the same text.
	out, err := output(context.Background(), runOpts{Timeout: 5 * time.Second, Max: 256},
		"env", "LC_ALL=C", "TZ=UTC0", "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	if s := strings.TrimSpace(out); err == nil && s != "" {
		return s, true
	}
	return "", false
}

// connRefused reports whether a dial failed because nothing listens there.
func connRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

// quoteArgs does nothing here (see the Windows version): the arguments
// reach the program as they are.
func quoteArgs(*exec.Cmd) {}
