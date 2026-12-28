package tools

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// An inline shell can leave a child holding the log. Share deletion so
// cleanup can unlink it even before the child closes its inherited handle.
func openManagedLog(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

const groupPrefix = `Global\gomcp-`

var openJobObject = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")

// The reaper retains the private, randomly named job object during drain.
// A peer can reopen that object even after its original leader has gone.
func drainIdentity(_ context.Context, j jobMeta) []byte {
	return []byte(j.WindowsGroup)
}

func signalDrain(j jobMeta, proof []byte, _ string) error {
	if j.WindowsGroup == "" || j.WindowsGroup != string(proof) {
		return errors.New("cannot verify the draining Windows job")
	}
	return stopNamedGroup(j.WindowsGroup, 0)
}

// While the shell is still live, verify membership before stopping it.
func signalJobGroup(j jobMeta, pid int, sig string) error {
	if j.WindowsGroup == "" {
		return signalGroup(pid, sig)
	}
	return stopNamedGroup(j.WindowsGroup, pid)
}

func stopNamedGroup(group string, pid int) error {
	name, err := windows.UTF16PtrFromString(groupPrefix + group)
	if err != nil {
		return err
	}
	const queryAndTerminate = 0x0004 | 0x0008 // JOB_OBJECT_QUERY | JOB_OBJECT_TERMINATE
	h, _, err := openJobObject.Call(queryAndTerminate, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return err
	}
	job := windows.Handle(h)
	defer windows.CloseHandle(job)
	pids, err := jobProcesses(job)
	if err != nil {
		return err
	}
	if len(pids) == 0 || pid != 0 && !slices.Contains(pids, uint32(pid)) {
		return errors.New("shell no longer belongs to the recorded Windows job")
	}
	return stopStartupGroup(job)
}

// Start the session wrapper inside a private Windows job object. MSYS can
// reparent helpers, so walking the shell's descendants after a failed
// startup can miss a process holding its log or workspace open. Supplying
// the job at process creation also covers children of a fast login profile.
func startSessionPipe(cmd *exec.Cmd, log *os.File) (startedPipe, error) {
	return startWindowsSession(cmd, log, nil)
}

func (m *jobManager) startManagedPipe(ctx context.Context, cmd *exec.Cmd, log *os.File) (startedPipe, error) {
	// Native tool workers read a private request from stdin. All foreground
	// shells, including cmd and PowerShell, need group ownership through EOF.
	if cmd.Stdin != nil {
		return startManagedCommand(cmd)
	}
	if err := ctx.Err(); err != nil {
		return startedPipe{}, err
	}
	return startWindowsSession(cmd, log, ctx)
}

func startWindowsSession(cmd *exec.Cmd, log *os.File, foreground context.Context) (startedPipe, error) {
	if cmd.Err != nil {
		return startedPipe{}, cmd.Err
	}
	path := cmd.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(cmd.Dir, path)
	}
	path, err := exec.LookPath(path)
	if err != nil {
		return startedPipe{}, err
	}
	exe, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return startedPipe{}, err
	}
	commandLine := windows.ComposeCommandLine(cmd.Args)
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.CmdLine != "" {
		commandLine = cmd.SysProcAttr.CmdLine
	}
	line, err := windows.UTF16PtrFromString(commandLine)
	if err != nil {
		return startedPipe{}, err
	}
	dir, err := windows.UTF16PtrFromString(cmd.Dir)
	if err != nil {
		return startedPipe{}, err
	}
	input, writer, err := os.Pipe()
	if err != nil {
		return startedPipe{}, err
	}
	defer input.Close()
	var group string
	var name *uint16
	if foreground != nil {
		group = rand.Text()
		name = windows.StringToUTF16Ptr(groupPrefix + group)
	}
	job, err := windows.CreateJobObject(nil, name)
	if err != nil {
		writer.Close()
		return startedPipe{}, err
	}
	proc, err := createSessionProcess(cmd, exe, line, dir, input, log, job)
	if err != nil {
		windows.CloseHandle(job)
		writer.Close()
		return startedPipe{}, err
	}
	windows.CloseHandle(proc.Thread)
	p := startedPipe{
		pid: int(proc.ProcessId), stdin: writer, windowsGroup: group,
		wait: func() (int, int) {
			defer windows.CloseHandle(proc.Process)
			defer writer.Close()
			var code uint32
			if _, err := windows.WaitForSingleObject(proc.Process, windows.INFINITE); err != nil {
				return -1, 0
			}
			if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
				return -1, 0
			}
			return int(code), 0
		},
		finishStartup: func(ready string) error {
			defer windows.CloseHandle(job)
			if ready == "" {
				return stopStartupGroup(job)
			}
			// Allow the user's command to leave the group. Until its
			// release is published, a dying launcher still stops the wrapper.
			err := releaseSessionProcess(job, ready)
			if err == nil {
				err = setStartupLimits(job, windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK)
			}
			if err != nil {
				return errors.Join(err, stopStartupGroup(job))
			}
			return nil
		},
	}
	if foreground != nil {
		// Managed foreground shells keep stdin closed. Unlike an interactive
		// launch, there is no wrapper waiting for a release marker. Keep the
		// group for cancellation and the original deadline, even after yield.
		writer.Close()
		p.stdin, p.finishStartup = nil, nil
		stopped := make(chan struct{})
		unlink := context.AfterFunc(foreground, func() {
			defer close(stopped)
			_ = stopStartupGroup(job)
		})
		// An inherited writer may still be running after the shell exits.
		// The caller retains the job object until it finishes reading.
		p.releaseGroup = func() {
			defer windows.CloseHandle(job)
			if unlink() {
				// Normal exit must not kill intentionally detached children.
				_ = setStartupLimits(job, 0)
			} else {
				<-stopped
			}
		}
	}
	return p, nil
}

func releaseSessionProcess(job windows.Handle, ready string) error {
	// Requiring the original marker avoids resurrecting a concurrently
	// removed job. The wrapper starts its command once the marker has data.
	f, err := os.OpenFile(ready, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	err = setStartupLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE|windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK)
	if err == nil {
		_, err = f.WriteString("go\n")
	}
	return errors.Join(err, f.Close())
}

func createSessionProcess(cmd *exec.Cmd, exe, line, dir *uint16, input, log *os.File, job windows.Handle) (windows.ProcessInformation, error) {
	var proc windows.ProcessInformation
	if err := setStartupLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
		return proc, err
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return proc, err
	}
	defer attrs.Delete()
	// Only these two handles may be inherited, including during concurrent
	// launches.
	var handles [2]windows.Handle
	self := windows.CurrentProcess()
	for i, f := range []*os.File{input, log} {
		if err := windows.DuplicateHandle(self, windows.Handle(f.Fd()), self, &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return proc, err
		}
		defer windows.CloseHandle(handles[i])
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return proc, err
	}
	const procThreadAttributeJobList = 0x0002000D
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return proc, err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = handles[0], handles[1], handles[1]
	// The POSIX wrapper restores session variables itself. Other shells
	// receive them in the same environment exec.Cmd would supply, encoded
	// as NUL-terminated UTF-16 entries followed by a final NUL.
	var env *uint16
	if cmd.Env != nil {
		var block []uint16
		for _, entry := range cmd.Environ() {
			value, err := windows.UTF16FromString(entry)
			if err != nil {
				return proc, err
			}
			block = append(block, value...)
		}
		block = append(block, 0, 0)
		env = &block[0]
	}
	err = windows.CreateProcess(exe, line, nil, nil, true, windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT, env, dir, &si.StartupInfo, &proc)
	return proc, err
}

func setStartupLimits(job windows.Handle, flags uint32) error {
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	return err
}

func stopStartupGroup(job windows.Handle) error {
	// Termination is asynchronous, and Windows drops a process from the
	// job's list when it reports its exit, before it has closed its
	// handles: a helper that is no longer listed can still hold the log,
	// the snapshot or the workspace open. A process handle is signalled
	// only once they are closed, so hold one for every listed process
	// before terminating it, and wait on them all before returning
	// ownership. Terminate on every pass, for a process started during
	// the last one.
	held := map[uint32]windows.Handle{}
	defer func() {
		for _, h := range held {
			windows.CloseHandle(h)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := jobProcesses(job)
		if err != nil {
			return err
		}
		for _, pid := range pids {
			if _, ok := held[pid]; !ok {
				if h, ok := openJobProcess(job, pid); ok {
					held[pid] = h
				}
			}
		}
		if len(pids) == 0 {
			break
		}
		if err := windows.TerminateJobObject(job, 1); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Windows still reports %d processes in the startup group", len(pids))
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, h := range held {
		left := uint32(max(time.Until(deadline), 0) / time.Millisecond)
		if ev, err := windows.WaitForSingleObject(h, left); err != nil {
			return err
		} else if ev != windows.WAIT_OBJECT_0 {
			return errors.New("a process of the startup group is still closing its handles")
		}
	}
	return nil
}

// jobProcesses lists the processes of job that have not reported their exit.
func jobProcesses(job windows.Handle) ([]uint32, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST: two DWORD counts, then the ids.
	const head = 8 / unsafe.Sizeof(uintptr(0))
	for n := uintptr(32); ; n *= 2 {
		buf := make([]uintptr, head+n)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])), uint32(uintptr(len(buf))*unsafe.Sizeof(buf[0])), nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			continue
		}
		if err != nil {
			return nil, err
		}
		listed := *(*uint32)(unsafe.Add(unsafe.Pointer(&buf[0]), 4)) // NumberOfProcessIdsInList
		pids := make([]uint32, listed)
		for i := range pids {
			pids[i] = uint32(buf[head+uintptr(i)])
		}
		return pids, nil
	}
}

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// openJobProcess opens pid to wait for it, unless it is no longer a process
// of job: one that ended since it was listed may have passed its pid on.
func openJobProcess(job windows.Handle, pid uint32) (windows.Handle, bool) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false // ended, and its handles are closed
	}
	var in int32
	if r, _, _ := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&in))); r != 0 && in == 0 {
		windows.CloseHandle(h)
		return 0, false
	}
	return h, true
}
