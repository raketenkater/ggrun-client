//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the user's command in its own group and kills the whole
// group on cancel or timeout, so shell children do not outlive the refresh.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

func statusShell(command string) []string { return []string{"sh", "-c", command} }
