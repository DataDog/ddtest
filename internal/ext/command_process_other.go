//go:build js || plan9 || wasip1

package ext

import (
	"os"
	"os/exec"
)

func configureCommandProcess(cmd *exec.Cmd) {}

func configureCommandProcessGroup(cmd *exec.Cmd) {}

func commandSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

func signalCommand(cmd *exec.Cmd, signal os.Signal) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Signal(signal)
}

// ConfigureProcessTree is a no-op where processes have no groups.
func ConfigureProcessTree(cmd *exec.Cmd) {}

// KillProcessTree kills cmd's process where processes have no groups.
func KillProcessTree(cmd *exec.Cmd) {
	_ = signalCommand(cmd, os.Kill)
}
