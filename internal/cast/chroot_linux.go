//go:build linux

package cast

import (
	"os"
	"os/exec"
	"syscall"
)

func setupChrootSysProcAttr(cmd *exec.Cmd, rootPath string) {
	if rootPath != "" {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Chroot: rootPath,
		}
	}
}

func terminateProcess(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}
