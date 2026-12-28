//go:build android

package procs

import (
	"errors"
	"os"
	"syscall"
)

func (p *Process) KillProcess() error {
	cmd := p.Cmd
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
func (p *Process) Setpgid() {
	cmd := p.Cmd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
