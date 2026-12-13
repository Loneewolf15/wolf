package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReadManifestResolvesRelativeCompilerAndRuntime(t *testing.T) {
	root := t.TempDir()
	manifestPath := filepath.Join(root, "lib", "wolf", "selfhost-toolchain.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := toolchainManifest{
		Version:       1,
		OS:            "test",
		Arch:          "test",
		Compiler:      "../../bin/wolf",
		RuntimeObject: "wolf_runtime.o",
		Linker:        "cc",
		LinkArgs:      []string{"-o", "<output>", "<object>", "<runtime>"},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	got, err := readManifest(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if want := filepath.Join(root, "bin", "wolf"); got.Compiler != want {
		t.Errorf("compiler = %q, want %q", got.Compiler, want)
	}
	if want := filepath.Join(filepath.Dir(manifestPath), "wolf_runtime.o"); got.RuntimeObject != want {
		t.Errorf("runtime = %q, want %q", got.RuntimeObject, want)
	}
}

func TestApplicationLinkArgsExpandsPortablePlaceholders(t *testing.T) {
	manifest := toolchainManifest{
		RuntimeObject: "wolf_runtime.o",
		LinkArgs:      []string{"-o", "<output>", "<object>", "<runtime>", "-lsodium"},
	}
	got, err := applicationLinkArgs(manifest, "build/main.o", "prefix/wolf_runtime.o", "build/app")
	if err != nil {
		t.Fatalf("build application arguments: %v", err)
	}
	want := []string{"-o", "build/app", "build/main.o", "prefix/wolf_runtime.o", "-lsodium"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("arguments = %#v, want %#v", got, want)
	}
}

func TestApplicationLinkArgsStillAcceptsLegacyTemplate(t *testing.T) {
	manifest := toolchainManifest{
		RuntimeObject: filepath.Join("old", "wolf_runtime.o"),
		LinkArgs:      []string{"-o", "old/app", "old/main.o", filepath.Join("old", "wolf_runtime.o"), "-lm"},
	}
	got, err := applicationLinkArgs(manifest, "build/main.o", "prefix/wolf_runtime.o", "build/app")
	if err != nil {
		t.Fatalf("build legacy application arguments: %v", err)
	}
	want := []string{"-o", "build/app", "build/main.o", "prefix/wolf_runtime.o", "-lm"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("arguments = %#v, want %#v", got, want)
	}
}
