//go:build !windows

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStatusTimeoutKillsGrandchild(t *testing.T) {
	skipWindows(t)
	home(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	var out bytes.Buffer
	statusTo([]string{"--name", "none", "--wrap-command", "sleep 30 & echo $! > " + pidFile + "; wait"}, strings.NewReader("{}"), &out)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("grandchild survived the timeout")
}
