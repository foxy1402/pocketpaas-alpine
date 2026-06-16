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
		Setpgid: true,
		Setsid:  true,
		Chroot:  rootfsPath,
	}
}

func killProcessGroup(pid int) {
	if pid > 0 {
		syscall.Kill(-pid, syscall.SIGTERM)
	}
}
