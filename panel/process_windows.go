package panel

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func startServiceProcess(cmd *exec.Cmd) (func() error, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create service job: %w", err)
	}
	closeJob := sync.OnceValue(func() error { return windows.CloseHandle(job) })
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = closeJob()
		return nil, fmt.Errorf("configure service job: %w", err)
	}

	// Attach the launcher before it can spawn a child that would escape the job.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		_ = closeJob()
		return nil, err
	}

	pid := uint32(cmd.Process.Pid)
	if err := assignProcessToJob(job, pid); err != nil {
		_ = cmd.Process.Kill()
		_ = closeJob()
		_ = cmd.Wait()
		return nil, fmt.Errorf("attach launcher to service job: %w", err)
	}
	if err := resumeServiceLauncher(pid); err != nil {
		_ = closeJob()
		_ = cmd.Wait()
		return nil, fmt.Errorf("resume service launcher: %w", err)
	}
	return closeJob, nil
}

func assignProcessToJob(job windows.Handle, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	return windows.AssignProcessToJobObject(job, process)
}

func resumeServiceLauncher(pid uint32) error {
	// os/exec retains the process handle and closes the initial thread handle.
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)

	entry := windows.ThreadEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID == pid {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(thread)
			_, err = windows.ResumeThread(thread)
			return err
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return errors.New("initial thread not found")
	}
	return err
}
