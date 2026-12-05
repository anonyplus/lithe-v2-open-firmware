//go:build !linux

package cast

import (
	"os"
	"os/exec"
)

func setupChrootSysProcAttr(_ *exec.Cmd, _ string) {
	// Chroot is a Linux-native syscall; no-op on non-Linux hosts
}

func terminateProcess(p *os.Process) error {
	return p.Kill()
}
