//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// shellCmd is command in the system shell, cmd.exe (%ComSpec%), its command
// line passed as typed (cmdLine), no window of its own. A cancel or the
// timeout ends the whole tree it started (taskkill /T): its children (a
// ping -n) would otherwise live on holding the output open.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	cmd := exec.CommandContext(ctx, comspec)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: cmdLine(comspec, command), HideWindow: true}
	cmd.Cancel = func() error {
		return killShellTree(cmd)
	}
	return cmd
}

// execCmd runs program with argv with no window, its whole tree killed on a
// cancel or timeout.
func execCmd(ctx context.Context, program string, argv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program, argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Cancel = func() error { return killShellTree(cmd) }
	return cmd
}

func killShellTree(cmd *exec.Cmd) error {
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := kill.Run(); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
