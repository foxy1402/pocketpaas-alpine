//go:build linux

package runtime

import (
	"log"
	"os/exec"
	"syscall"
)

// chrootEnabled is probed at startup. When running as root on Alpine Linux,
// CAP_SYS_CHROOT is always available.
var chrootEnabled bool

func init() {
	if err := syscall.Chroot("/"); err == nil {
		chrootEnabled = true
	} else {
		log.Printf("runtime: chroot(2) unavailable (%v) — apps will run in rootfs-prefix mode", err)
	}
}

func setSysProcAttr(cmd *exec.Cmd, rootfsPath string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
		Chroot: rootfsPath,
	}
}

// killProcessGroupSignal signals the whole process group: SIGTERM when
// graceful, SIGKILL otherwise. The child runs in its own session (Setsid), so
// a negative PID targets the group leader's session members.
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
