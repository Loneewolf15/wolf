package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"wolf/internal/compiler"
)

func TestTask03(t *testing.T) {
	testdata := "testdata"
	wolfFile := filepath.Join(testdata, "_task03.wolf")
	outDir := filepath.Join(testdata, "wolf_out_task03")
	os.MkdirAll(outDir, 0755)

	c := compiler.New()
	c.ProjectRoot = testdata
	source, _ := os.ReadFile(wolfFile)
	c.OutDir = outDir
	_, err := c.Build(string(source), wolfFile)
	if err != nil {
		t.Fatalf("Failed to compile %s: %v", wolfFile, err)
	}

	binPath := filepath.Join(outDir, "_task03")
	cmd := exec.Command(binPath)
	
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	cmd.Run()

	errStr := stderr.String()
	if !strings.Contains(errStr, "[WOLF-PERF] N+1 Query Detected") {
		t.Errorf("Expected stderr to contain WOLF-PERF N+1 warning, got: %s\nStdout: %s", errStr, stdout.String())
	}
	if !strings.Contains(errStr, "SELECT * FROM users") {
		t.Errorf("Expected stderr to contain SELECT * FROM users, got: %s", errStr)
	}
}
