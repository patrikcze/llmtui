//go:build !windows

package tools

import (
	"context"
	"os/exec"
)

// shellCommand runs line with the platform shell, exactly as it was approved.
func shellCommand(ctx context.Context, line string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", line)
}
