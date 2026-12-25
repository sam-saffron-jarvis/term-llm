//go:build !windows

package processinfo

import "syscall"

// ProcessIsDetached reports whether attr starts the child in a new session.
func ProcessIsDetached(attr *syscall.SysProcAttr) bool {
	return attr != nil && attr.Setsid
}

// KillProcess forcefully terminates pid.
func KillProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}
