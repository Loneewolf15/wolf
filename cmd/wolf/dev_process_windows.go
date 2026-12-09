//go:build windows

package main

import (
	"os"
	"os/exec"
)

func configureDevProcess(*exec.Cmd) {}

func terminateDevProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func devShutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

func signalDevReload(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Signal(os.Interrupt)
}
