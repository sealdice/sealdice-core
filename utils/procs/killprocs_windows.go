//go:build windows

package procs

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func (p *Process) KillProcess() error {
	cmd := p.Cmd
	err := cmd.Process.Kill()
	if err == nil {
		return nil
	}
	// On Windows, Wait releases the process handle (statusReleased -> syscall.EINVAL),
	// and TerminateProcess on an already-exited process before Wait returns ACCESS_DENIED.
	if errors.Is(err, syscall.EINVAL) {
		return os.ErrProcessDone
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) && windowsProcessExited(cmd.Process.Pid) {
		return os.ErrProcessDone
	}
	return err
}

func windowsProcessExited(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == windows.WAIT_OBJECT_0
}

func (p *Process) Setpgid() {
}
