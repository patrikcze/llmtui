package tools

import (
	"context"
	"os/exec"
	"syscall"
)

// shellCommand runs line with the platform shell, exactly as it was approved.
// The line is not passed as an argument: Go would escape its quotes with
// backslashes, which cmd.exe does not understand. With /S, cmd.exe removes
// the outer pair of quotes and runs what is between them unchanged.
func shellCommand(ctx context.Context, line string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /S /C "` + line + `"`}
	return cmd
}
