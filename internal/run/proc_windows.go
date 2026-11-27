//go:build windows

package run

import (
	"os/exec"
	"strconv"
)

func configure(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	}
}

// KillTree terminates a started process and its children. Console processes (node, python,
// go run) ignore a graceful taskkill, so it is forced: /T /F is synchronous on Windows.
func KillTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}

// ForceKillTree kills a process tree without grace.
func ForceKillTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}

// Detach is a no-op on Windows; taskkill /T handles the tree.
func Detach(cmd *exec.Cmd) {}

// GroupAlive is approximated on Windows: taskkill /T /F is synchronous.
func GroupAlive(cmd *exec.Cmd) bool { return false }
