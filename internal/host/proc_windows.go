//go:build windows

package host

import "os/exec"

func setProcessGroup(_ *exec.Cmd) {}

func detachTerminal(_ *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
