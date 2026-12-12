//go:build !unix && !windows

package main

import (
	"context"
	"os/exec"
)

// shellCmd is command in a shell, where the minion knows no other.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	return execCmd(ctx, "/bin/sh", []string{"-c", command})
}

func execCmd(ctx context.Context, program string, argv []string) *exec.Cmd {
	return exec.CommandContext(ctx, program, argv...)
}
