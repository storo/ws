//go:build windows

package run

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// platformShell passes the line to cmd.exe verbatim. Building it through exec's argument
// escaping would turn inner quotes into \" (which cmd.exe does not understand) and break
// commands such as `claude -p --allowedTools "Bash,Read"`. With /s, cmd strips exactly the
// outer pair of quotes and runs the rest unchanged.
func platformShell(ctx context.Context, line string) *exec.Cmd {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.CommandContext(ctx, comspec)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + line + `"`}
	return cmd
}
