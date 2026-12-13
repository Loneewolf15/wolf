package compiler

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// selfHostToolchainManifest records the native runtime and link command
// produced while bootstrapping src/compiler/main.wolf. The Wolf-built compiler
// can then build applications without asking Go to reconstruct the toolchain.
type selfHostToolchainManifest struct {
	Version       int      `json:"version"`
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	Compiler      string   `json:"compiler"`
	RuntimeObject string   `json:"runtime_object"`
	RuntimeAPI    string   `json:"runtime_api_object,omitempty"`
	RuntimeCGI    string   `json:"runtime_cgi_object,omitempty"`
	Linker        string   `json:"linker"`
	LinkArgs      []string `json:"link_args"`
	LinkPrefix    []string `json:"link_prefix"`
	LinkSuffix    []string `json:"link_suffix"`
}

func writeSelfHostToolchainManifest(outDir, compilerPath, runtimeObject, runtimeAPI, runtimeCGI, linker string, linkArgs []string) error {
	absolute := func(path string) (string, error) {
		if path == "" {
			return "", nil
		}
		return filepath.Abs(path)
	}

	compilerPath, err := absolute(compilerPath)
	if err != nil {
		return fmt.Errorf("resolve self-host compiler path: %w", err)
	}
	runtimeObject, err = absolute(runtimeObject)
	if err != nil {
		return fmt.Errorf("resolve self-host runtime path: %w", err)
	}
	runtimeAPI, err = absolute(runtimeAPI)
	if err != nil {
		return fmt.Errorf("resolve self-host API runtime path: %w", err)
	}
	runtimeCGI, err = absolute(runtimeCGI)
	if err != nil {
		return fmt.Errorf("resolve self-host CGI runtime path: %w", err)
	}
	outDir, err = filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve self-host output directory: %w", err)
	}

	linkPrefix, linkSuffix, err := selfHostLinkSegments(runtimeObject, linkArgs)
	if err != nil {
		return err
	}
	manifest := selfHostToolchainManifest{
		Version:       1,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Compiler:      compilerPath,
		RuntimeObject: runtimeObject,
		RuntimeAPI:    runtimeAPI,
		RuntimeCGI:    runtimeCGI,
		// The bootstrap runner's absolute compiler path is not portable to a
		// developer machine. The native build driver launches through PATH, so
		// keep only the executable name in installed/released manifests.
		Linker:        filepath.Base(linker),
		LinkArgs:      append([]string(nil), linkArgs...),
		LinkPrefix:    linkPrefix,
		LinkSuffix:    linkSuffix,
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encode self-host toolchain manifest: %w", err)
	}
	data = append(data, '\n')

	manifestPath := filepath.Join(outDir, "selfhost-toolchain.json")
	tmpPath := manifestPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		return fmt.Errorf("write self-host toolchain manifest: %w", err)
	}
	if err := os.Rename(tmpPath, manifestPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("install self-host toolchain manifest: %w", err)
	}
	return nil
}

// selfHostLinkSegments stores the stable linker flags around the three paths
// that must vary for each Wolf build. The Wolf-native driver can then assemble
// a fresh argument array without comparing or mutating dynamic string entries.
func selfHostLinkSegments(runtimeObject string, linkArgs []string) ([]string, []string, error) {
	outputFlagIndex, objectIndex, runtimeIndex := -1, -1, -1
	for i, arg := range linkArgs {
		if arg == "-o" && i+1 < len(linkArgs) {
			outputFlagIndex = i
		}
		if filepath.Base(arg) == "main.o" {
			objectIndex = i
		}
		if filepath.Base(arg) == filepath.Base(runtimeObject) {
			runtimeIndex = i
		}
	}
	if outputFlagIndex < 0 || objectIndex != outputFlagIndex+2 || runtimeIndex != objectIndex+1 {
		return nil, nil, fmt.Errorf("self-host linker arguments must contain contiguous -o, output, main.o, and runtime object entries")
	}
	return append([]string{}, linkArgs[:outputFlagIndex]...), append([]string{}, linkArgs[runtimeIndex+1:]...), nil
}
