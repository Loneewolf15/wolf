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

func TestBug052(t *testing.T) {
	testdata := "testdata"
	wolfFile := filepath.Join(testdata, "_bug_052.wolf")
	outDir := filepath.Join(testdata, "wolf_out_bug052")
	os.MkdirAll(outDir, 0755)

	c := compiler.New()
	c.ProjectRoot = testdata
	source, _ := os.ReadFile(wolfFile)
	c.OutDir = outDir
	_, err := c.Build(string(source), wolfFile)
	if err != nil {
		t.Fatalf("Failed to compile %s: %v", wolfFile, err)
	}

	binPath := filepath.Join(outDir, "_bug_052")
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(), "WOLF_DB_PORT=9999", "WOLF_DB_HOST=127.0.0.1", "WOLF_DB_USER=root", "WOLF_DB_PASS=", "WOLF_DB_NAME=test")
	
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err == nil {
		// Even if the script catches the error, we just want to verify stdout
	}

	outStr := stdout.String()
	if !strings.Contains(outStr, "CAUGHT: [WOLF-QB] wolf_qb_create: NULL connection") {
		t.Errorf("Expected stdout to contain WOLF-QB poisoned error, got: %s\nStderr: %s", outStr, stderr.String())
	}
}
