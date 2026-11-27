//go:build !windows

package run

import (
	"context"
	"os/exec"
)

func platformShell(ctx context.Context, line string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", line)
}
