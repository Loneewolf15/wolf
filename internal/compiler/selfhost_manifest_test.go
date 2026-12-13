package compiler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestWriteSelfHostToolchainManifestIncludesOptionalRuntimeVariants(t *testing.T) {
	root := t.TempDir()
	paths := []string{
		filepath.Join(root, "wolf.exe"),
		filepath.Join(root, "runtime-script.o"),
		filepath.Join(root, "runtime-api.o"),
		filepath.Join(root, "runtime-cgi.o"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("placeholder"), 0600); err != nil {
			t.Fatalf("write manifest fixture %s: %v", path, err)
		}
	}

	linkArgs := []string{"-o", filepath.Join(root, "wolf.exe"), filepath.Join(root, "main.o"), filepath.Join(root, "runtime-script.o"), "-g"}
	linkerPath := filepath.Join(root, "toolchain", "bin", "cc")
	if err := writeSelfHostToolchainManifest(root, paths[0], paths[1], paths[2], paths[3], linkerPath, linkArgs); err != nil {
		t.Fatalf("write toolchain manifest: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, "selfhost-toolchain.json"))
	if err != nil {
		t.Fatalf("read toolchain manifest: %v", err)
	}
	var manifest selfHostToolchainManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode toolchain manifest: %v", err)
	}
	for field, path := range map[string]string{
		"runtime_object":     paths[1],
		"runtime_api_object": paths[2],
		"runtime_cgi_object": paths[3],
	} {
		want, err := filepath.Abs(path)
		if err != nil {
			t.Fatalf("resolve expected %s path: %v", field, err)
		}
		var got string
		switch field {
		case "runtime_object":
			got = manifest.RuntimeObject
		case "runtime_api_object":
			got = manifest.RuntimeAPI
		case "runtime_cgi_object":
			got = manifest.RuntimeCGI
		}
		if got != want {
			t.Errorf("%s = %q, want %q", field, got, want)
		}
	}
	wantLinkArgs := []string{"-o", "<output>", "<object>", "<runtime>", "-g"}
	if !reflect.DeepEqual(manifest.LinkArgs, wantLinkArgs) {
		t.Errorf("link_args = %#v, want portable template %#v", manifest.LinkArgs, wantLinkArgs)
	}
	if want := filepath.Base(linkerPath); manifest.Linker != want {
		t.Errorf("linker = %q, want portable executable name %q", manifest.Linker, want)
	}
	if len(manifest.LinkPrefix) != 0 {
		t.Errorf("link_prefix = %#v, want empty prefix", manifest.LinkPrefix)
	}
	if want := []string{"-g"}; !reflect.DeepEqual(manifest.LinkSuffix, want) {
		t.Errorf("link_suffix = %#v, want %#v", manifest.LinkSuffix, want)
	}
}

func TestPortableSelfHostLinkFlagsRemoveRunnerSearchPaths(t *testing.T) {
	root := t.TempDir()
	linker := filepath.Join(root, "bin", "clang")
	searchPath := filepath.Join(root, "lib")
	if runtime.GOOS == "windows" {
		linker = filepath.Join(root, "ucrt64", "bin", "gcc.exe")
		searchPath = filepath.Join(root, "ucrt64", "bin", "..", "lib")
	} else {
		searchPath = "/usr/lib/x86_64-linux-gnu"
	}
	args := []string{"-L" + searchPath, "-lsodium", "-Wl,-rpath," + searchPath, "-pthread"}
	got, err := portableSelfHostLinkFlags(args, linker)
	if err != nil {
		t.Fatalf("normalize default search paths: %v", err)
	}
	want := []string{"-lsodium", "-pthread"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("portable flags = %#v, want %#v", got, want)
	}

	customPath := filepath.Join(root, "custom-libraries")
	_, err = portableSelfHostLinkFlags([]string{"-L" + customPath}, linker)
	if err == nil || !strings.Contains(err.Error(), "non-portable library search path") {
		t.Fatalf("custom absolute search path error = %v, want a clear portability error", err)
	}
	_, err = portableSelfHostLinkFlags([]string{customPath}, linker)
	if err == nil || !strings.Contains(err.Error(), "absolute linker argument") {
		t.Fatalf("absolute linker input error = %v, want a clear portability error", err)
	}
}

func TestReproducibleWindowsLinkArgs(t *testing.T) {
	base := []string{"-o", "app.exe", "main.o"}
	got := reproducibleWindowsLinkArgs("windows", append([]string(nil), base...))
	want := []string{"-o", "app.exe", "main.o", "-Wl,--no-insert-timestamp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Windows linker args = %#v, want %#v", got, want)
	}
	if got := reproducibleWindowsLinkArgs("linux", append([]string(nil), base...)); !reflect.DeepEqual(got, base) {
		t.Fatalf("Linux linker args changed: %#v", got)
	}
	if got := reproducibleWindowsLinkArgs("windows", append([]string(nil), want...)); !reflect.DeepEqual(got, want) {
		t.Fatalf("existing Windows timestamp flag was duplicated: %#v", got)
	}
}
