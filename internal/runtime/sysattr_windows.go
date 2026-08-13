//go:build windows

package runtime

import "os/exec"

const chrootEnabled = false

func setSysProcAttr(_ *exec.Cmd, _ string) {}

// killProcessGroupSignal is a no-op on Windows: there are no process groups
// to signal here, and stop()/kill() escalate via cmd.Process / context cancel.
func killProcessGroupSignal(_ int, _ bool) {}
