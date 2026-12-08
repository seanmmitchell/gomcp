package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Start the session wrapper inside a private Windows job object. MSYS can
// reparent helpers, so walking the shell's descendants after a failed
// startup can miss a process holding its log or workspace open. Supplying
// the job at process creation also covers children of a fast login profile.
func startSessionPipe(cmd *exec.Cmd, log *os.File) (startedPipe, error) {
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
	line, err := windows.UTF16PtrFromString(cmd.SysProcAttr.CmdLine)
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
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		writer.Close()
		return startedPipe{}, err
	}
	proc, err := createSessionProcess(exe, line, dir, input, log, job)
	if err != nil {
		windows.CloseHandle(job)
		writer.Close()
		return startedPipe{}, err
	}
	windows.CloseHandle(proc.Thread)
	return startedPipe{
		pid: int(proc.ProcessId), stdin: writer,
		wait: func() int {
			defer windows.CloseHandle(proc.Process)
			defer writer.Close()
			var code uint32
			if _, err := windows.WaitForSingleObject(proc.Process, windows.INFINITE); err != nil {
				return -1
			}
			if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
				return -1
			}
			return int(code)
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
	}, nil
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

func createSessionProcess(exe, line, dir *uint16, input, log *os.File, job windows.Handle) (windows.ProcessInformation, error) {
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
	// launches. The session wrapper inherits gomcp's environment and sources
	// the saved exports itself, as it does on Unix.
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
	err = windows.CreateProcess(exe, line, nil, nil, true, windows.EXTENDED_STARTUPINFO_PRESENT, nil, dir, &si.StartupInfo, &proc)
	return proc, err
}

func setStartupLimits(job windows.Handle, flags uint32) error {
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	return err
}

func stopStartupGroup(job windows.Handle) error {
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return err
	}
	// Termination is asynchronous. Wait until even the last helper has
	// exited before returning ownership of the snapshot and workspace.
	var pids struct {
		assigned, listed uint32
		first            uintptr
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&pids)), uint32(unsafe.Sizeof(pids)), nil)
		if err == nil && pids.assigned == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Windows still reports %d processes in the startup group", pids.assigned)
		}
	}
}
