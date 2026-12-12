package devserver

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
)

// DevServer manages the lifecycle of the compiled Wolf application during dev mode.
type DevServer struct {
	cmd *exec.Cmd
	mu  sync.Mutex
}

// New returns a new DevServer instance.
func New() *DevServer {
	return &DevServer{}
}

// Start launches the compiled binary as a child process.
// It sets the PORT environment variable.
func (d *DevServer) Start(binary string, port int) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.cmd != nil {
		return errors.New("dev server already running")
	}

	cmd := exec.Command(binary)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	configureProcess(cmd)

	// Set environment variables, notably PORT
	env := os.Environ()
	env = append(env, fmt.Sprintf("PORT=%d", port))
	cmd.Env = env

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start dev server binary %s: %w", binary, err)
	}

	d.cmd = cmd

	// Wait in a separate goroutine to avoid leaving zombie processes,
	// but we don't care about the exit error since we might kill it intentionally.
	go func(c *exec.Cmd) {
		_ = c.Wait()
	}(cmd)

	return nil
}

// Stop gracefully stops the child process if it's running.
func (d *DevServer) Stop() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.cmd == nil || d.cmd.Process == nil {
		return nil
	}

	if err := terminateProcess(d.cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("failed to stop dev server: %w", err)
	}

	d.cmd = nil
	return nil
}

// Restart stops the current process (if any) and starts a new one with the given binary.
func (d *DevServer) Restart(binary string, port int) error {
	if err := d.Stop(); err != nil {
		return err
	}
	return d.Start(binary, port)
}
