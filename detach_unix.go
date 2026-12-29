//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// detach lets the daemon outlive the helper that started it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	return err == nil && p.Signal(syscall.Signal(0)) == nil
}
