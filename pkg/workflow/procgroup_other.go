//go:build !unix

package workflow

import (
	"os"
	"os/exec"
)

func setProcessGroup(_ *exec.Cmd) {}

func forceKillProcessGroup(proc *os.Process) {
	if proc == nil {
		return
	}
	_ = proc.Kill()
}
