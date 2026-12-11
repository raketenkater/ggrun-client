package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// setProcessGroup kills the whole process tree on cancel or timeout.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		if err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// statusShell mirrors Claude Code: Git Bash when installed, else PowerShell.
func statusShell(command string) []string {
	if p := os.Getenv("CLAUDE_CODE_GIT_BASH_PATH"); p != "" {
		return []string{p, "-c", command}
	}
	if git, err := exec.LookPath("git"); err == nil {
		bash := filepath.Join(filepath.Dir(git), "..", "bin", "bash.exe")
		if _, err := os.Stat(bash); err == nil {
			return []string{bash, "-c", command}
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return []string{p, "-c", command}
	}
	return []string{"powershell", "-NoProfile", "-Command", command}
}
