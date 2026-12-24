//go:build windows

package androidshare

import (
	"os"
	"os/exec"
)

func configurePipeShellProcessGroup(cmd *exec.Cmd) {}

func interruptPipeShellProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
	}
}

func killPipeShellProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
