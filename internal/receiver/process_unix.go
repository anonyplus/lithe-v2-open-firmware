//go:build unix

package receiver

import (
	"os"
	"os/exec"
	"syscall"
)

func configureProcess(cmd *exec.Cmd)      {}
func terminateProcess(p *os.Process) bool { _ = p.Signal(syscall.SIGTERM); return false }
