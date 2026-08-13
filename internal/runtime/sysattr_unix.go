//go:build !linux && !windows

package runtime

import (
	"os/exec"
	"syscall"
)

// chrootEnabled is false on non-Linux platforms; startProcess uses host-path
// prefixing instead.
const chrootEnabled = false

func setSysProcAttr(cmd *exec.Cmd, _ string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroupSignal signals the whole process group: SIGTERM when
// graceful, SIGKILL otherwise.
func killProcessGroupSignal(pid int, graceful bool) {
	if pid <= 0 {
		return
	}
	if graceful {
		syscall.Kill(-pid, syscall.SIGTERM)
	} else {
		syscall.Kill(-pid, syscall.SIGKILL)
	}
}
