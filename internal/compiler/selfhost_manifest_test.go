package compiler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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
	if !reflect.DeepEqual(manifest.LinkArgs, linkArgs) {
		t.Errorf("link_args = %#v, want %#v", manifest.LinkArgs, linkArgs)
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
