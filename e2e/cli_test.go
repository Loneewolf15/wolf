package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var (
	buildCLIMu   sync.Mutex
	buildCLIOnce sync.Once
	builtCLIBin  string
)

func buildWolfCLI(t *testing.T) string {
	t.Helper()

	buildCLIMu.Lock()
	defer buildCLIMu.Unlock()

	buildCLIOnce.Do(func() {
		_, filename, _, _ := runtime.Caller(0)
		projectRoot := filepath.Join(filepath.Dir(filename), "..")
		builtCLIBin = filepath.Join(projectRoot, "wolf_test_bin")
		
		cmd := exec.Command("go", "build", "-o", builtCLIBin, "./cmd/wolf")
		cmd.Dir = projectRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Failed to build wolf binary: %v\n%s", err, string(out))
		}
	})

	return builtCLIBin
}

func runWolfCLI(t *testing.T, binPath string, dir string, expectSuccess bool, args ...string) string {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if expectSuccess && err != nil {
		t.Fatalf("wolf %s failed: %v\nOutput: %s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func TestPackagerCLI_InitAdd(t *testing.T) {
	binPath := buildWolfCLI(t)

	// Create a temporary isolated workspace
	tmpDir, err := os.MkdirTemp("", "wolf_cli_test_*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Test: wolf init
	out := runWolfCLI(t, binPath, tmpDir, true, "init")
	if !strings.Contains(out, "generated wolf.mod") {
		t.Errorf("Expected 'generated wolf.mod' in output, got: %s", out)
	}

	// Verify wolf.mod exists and contains the expected DSL
	modPath := filepath.Join(tmpDir, "wolf.mod")
	content, err := os.ReadFile(modPath)
	if err != nil {
		t.Fatalf("Failed to read generated wolf.mod: %v", err)
	}
	modStr := string(content)
	if !strings.Contains(modStr, "module github.com/myorg/myapp") {
		t.Errorf("wolf.mod missing expected module name. Got: %s", modStr)
	}
	
	// Test: wolf add
	outAdd := runWolfCLI(t, binPath, tmpDir, false, "add", "github.com/wolflang/dummy-pkg", "main")
	if !strings.Contains(outAdd, "added github.com/wolflang/dummy-pkg @ main") {
		t.Errorf("Expected 'added github.com/wolflang/dummy-pkg' in output, got: %s", outAdd)
	}

	// Verify the dependency was appended to wolf.mod using Go DSL logic
	content, _ = os.ReadFile(modPath)
	modStr = string(content)
	if !strings.Contains(modStr, "require (") || !strings.Contains(modStr, "github.com/wolflang/dummy-pkg") {
		t.Errorf("wolf.mod did not properly update require block. Got: %s", modStr)
	}
}

func TestPackagerCLI_Publish(t *testing.T) {
	binPath := buildWolfCLI(t)

	tmpDir, err := os.MkdirTemp("", "wolf_cli_publish_test_*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Publish requires git repo
	exec.Command("git", "-C", tmpDir, "init").Run()
	
	// Init wolf.mod
	runWolfCLI(t, binPath, tmpDir, true, "init")
	
	// Attempt publish
	out := runWolfCLI(t, binPath, tmpDir, false, "publish")
	// Since we don't have clean working tree, it should complain about git working directory
	if !strings.Contains(out, "git working directory is not clean") {
		t.Errorf("Expected publish to complain about clean working directory, got: %s", out)
	}
}
