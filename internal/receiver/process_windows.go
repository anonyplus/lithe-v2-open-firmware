package receiver

import (
	"os"
	"os/exec"
	"syscall"
)

func configureProcess(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }

// A detached Windows child has no portable graceful interrupt. Report forced
// termination explicitly; do not claim a Unix SIGTERM cleanup on this platform.
func terminateProcess(p *os.Process) bool { _ = p.Kill(); return true }
