package devserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestDevServerStartStop(t *testing.T) {
	// Create a dummy binary that just sleeps
	tempDir := t.TempDir()
	dummySrc := filepath.Join(tempDir, "dummy.go")
	dummyBin := filepath.Join(tempDir, "dummy")
	
	err := os.WriteFile(dummySrc, []byte(`
package main
import (
	"fmt"
	"time"
)
func main() {
	fmt.Println("Dummy running")
	time.Sleep(10 * time.Second)
}
`), 0644)
	if err != nil {
		t.Fatalf("Failed to write dummy source: %v", err)
	}

	buildCmd := exec.Command("go", "build", "-o", dummyBin, dummySrc)
	if err := buildCmd.Run(); err != nil {
		t.Fatalf("Failed to build dummy binary: %v", err)
	}

	ds := New()
	
	// Start the dummy binary
	if err := ds.Start(dummyBin, 8080); err != nil {
		t.Fatalf("Failed to start DevServer: %v", err)
	}

	// Verify it's running
	if ds.cmd == nil || ds.cmd.Process == nil {
		t.Fatalf("Expected cmd and Process to be populated")
	}

	// Give it a moment to start up
	time.Sleep(100 * time.Millisecond)

	// Stop it
	if err := ds.Stop(); err != nil {
		t.Fatalf("Failed to stop DevServer: %v", err)
	}

	// Give it a moment to die
	time.Sleep(100 * time.Millisecond)

	// Restart
	if err := ds.Restart(dummyBin, 8081); err != nil {
		t.Fatalf("Failed to restart DevServer: %v", err)
	}
	
	if err := ds.Stop(); err != nil {
		t.Fatalf("Failed to stop DevServer again: %v", err)
	}
}
