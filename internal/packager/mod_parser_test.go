package packager

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseModFile(t *testing.T) {
	content := `module github.com/user/project

version 1.2.3
description "Test project"

require (
	github.com/wolflang/dummy-pkg v1.0.0
	github.com/other/pkg v2.1.3
)
`
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "wolf.mod")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := ParseModFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if m.Name != "github.com/user/project" {
		t.Errorf("expected module github.com/user/project, got %s", m.Name)
	}
	if m.Version != "1.2.3" {
		t.Errorf("expected version 1.2.3, got %s", m.Version)
	}
	if m.Description != "Test project" {
		t.Errorf("expected description Test project, got %s", m.Description)
	}
	if len(m.Dependencies) != 2 {
		t.Errorf("expected 2 dependencies, got %d", len(m.Dependencies))
	}
	if m.Dependencies["github.com/wolflang/dummy-pkg"] != "v1.0.0" {
		t.Errorf("expected v1.0.0 for dummy-pkg, got %s", m.Dependencies["github.com/wolflang/dummy-pkg"])
	}
}

func TestParseModFileSingleLine(t *testing.T) {
	content := `module myapp
require github.com/wolflang/single v2.0.0
`
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "wolf.mod")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	m, err := ParseModFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(m.Dependencies) != 1 {
		t.Errorf("expected 1 dependency, got %d", len(m.Dependencies))
	}
	if m.Dependencies["github.com/wolflang/single"] != "v2.0.0" {
		t.Errorf("expected v2.0.0, got %s", m.Dependencies["github.com/wolflang/single"])
	}
}
