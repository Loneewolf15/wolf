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
	LinkIndexes   []int    `json:"link_indexes"`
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

	manifest := selfHostToolchainManifest{
		Version:       1,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Compiler:      compilerPath,
		RuntimeObject: runtimeObject,
		RuntimeAPI:    runtimeAPI,
		RuntimeCGI:    runtimeCGI,
		Linker:        linker,
		LinkArgs:      append([]string(nil), linkArgs...),
		LinkIndexes:   selfHostLinkIndexes(runtimeObject, linkArgs),
	}
	if len(manifest.LinkIndexes) != 3 || manifest.LinkIndexes[0] < 0 || manifest.LinkIndexes[1] < 0 || manifest.LinkIndexes[2] < 0 {
		return fmt.Errorf("self-host linker arguments must contain -o, main.o, and the runtime object")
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

// selfHostLinkIndexes records the positions that the Wolf-native linker driver
// must replace. The bootstrap compiler's generated dynamic string equality
// has not been reliable across A→B rebuilds, so these structural positions
// avoid rediscovering known arguments from their string values at each stage.
func selfHostLinkIndexes(runtimeObject string, linkArgs []string) []int {
	outputFlagIndex, objectIndex, runtimeIndex := -1, -1, -1
	for i, arg := range linkArgs {
		switch {
		case arg == "-o" && i+1 < len(linkArgs):
			outputFlagIndex = i
		case filepath.Base(arg) == "main.o":
			objectIndex = i
		case filepath.Base(arg) == filepath.Base(runtimeObject):
			runtimeIndex = i
		}
	}
	return []int{outputFlagIndex, objectIndex, runtimeIndex}
}
