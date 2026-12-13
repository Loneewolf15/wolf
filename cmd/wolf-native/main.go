// wolf-native is a small, cross-platform launcher for the Wolf-built compiler.
// It asks that compiler for LLVM IR, verifies and lowers it, then links against
// the runtime and linker contract recorded during the initial Go bootstrap.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type toolchainManifest struct {
	Version       int      `json:"version"`
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	Compiler      string   `json:"compiler"`
	RuntimeObject string   `json:"runtime_object"`
	Linker        string   `json:"linker"`
	LinkArgs      []string `json:"link_args"`
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "wolf-native:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "build" {
		return errors.New("usage: wolf-native build [--compiler path] [--manifest path] [--project dir] [--strict] [-o output] <source.wolf>")
	}

	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	compilerPath := flags.String("compiler", defaultCompilerPath(), "path to the Wolf-built compiler")
	manifestPath := flags.String("manifest", filepath.Join("wolf_out", "selfhost-toolchain.json"), "bootstrap toolchain manifest")
	projectDir := flags.String("project", "", "project root for imports and sibling Wolf sources")
	outputPath := flags.String("o", "", "output executable path")
	strict := flags.Bool("strict", false, "reject resolver and type-checker errors")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("build requires exactly one .wolf source file")
	}
	sourcePath, err := filepath.Abs(flags.Arg(0))
	if err != nil {
		return fmt.Errorf("resolve source path: %w", err)
	}
	if !strings.EqualFold(filepath.Ext(sourcePath), ".wolf") {
		return fmt.Errorf("source must have a .wolf extension: %s", sourcePath)
	}

	manifest, err := readManifest(*manifestPath)
	if err != nil {
		return err
	}
	if manifest.OS != runtime.GOOS || manifest.Arch != runtime.GOARCH {
		return fmt.Errorf("toolchain targets %s/%s, current host is %s/%s", manifest.OS, manifest.Arch, runtime.GOOS, runtime.GOARCH)
	}
	compiler := *compilerPath
	if compiler == defaultCompilerPath() && manifest.Compiler != "" {
		compiler = manifest.Compiler
	}
	if _, err := os.Stat(compiler); err != nil {
		return fmt.Errorf("Wolf-built compiler not found at %s: %w", compiler, err)
	}
	if _, err := os.Stat(manifest.RuntimeObject); err != nil {
		return fmt.Errorf("bootstrap runtime object not found at %s: %w", manifest.RuntimeObject, err)
	}

	project := *projectDir
	if project == "" {
		project = filepath.Dir(sourcePath)
	}
	project, err = filepath.Abs(project)
	if err != nil {
		return fmt.Errorf("resolve project directory: %w", err)
	}
	if info, err := os.Stat(project); err != nil || !info.IsDir() {
		return fmt.Errorf("project directory does not exist: %s", project)
	}

	output := *outputPath
	if output == "" {
		stem := strings.TrimSuffix(filepath.Base(sourcePath), filepath.Ext(sourcePath))
		output = filepath.Join(filepath.Dir(sourcePath), stem)
	}
	if runtime.GOOS == "windows" && filepath.Ext(output) == "" {
		output += ".exe"
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(output), ".wolf-native-build-")
	if err != nil {
		return fmt.Errorf("create temporary build directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	llvmPath := filepath.Join(tmpDir, "program.ll")
	bitcodePath := filepath.Join(tmpDir, "program.bc")
	objectPath := filepath.Join(tmpDir, "main.o")
	tmpOutput := filepath.Join(tmpDir, filepath.Base(output))

	compilerArgs := []string{sourcePath, "--project", project, "--emit-llvm"}
	if *strict {
		compilerArgs = append(compilerArgs, "--strict")
	}
	compile := exec.CommandContext(ctx, compiler, compilerArgs...)
	var llvm bytes.Buffer
	var compilerDiagnostics bytes.Buffer
	compile.Stdout = &llvm
	compile.Stderr = &compilerDiagnostics
	if err := compile.Run(); compilerDiagnostics.Len() > 0 {
		_, _ = io.Copy(stderr, &compilerDiagnostics)
		if err != nil {
			return fmt.Errorf("Wolf compiler failed: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("Wolf compiler failed: %w", err)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(llvm.Bytes()), []byte("; ModuleID = '")) {
		return errors.New("Wolf compiler did not emit a clean LLVM module")
	}
	if err := os.WriteFile(llvmPath, llvm.Bytes(), 0600); err != nil {
		return fmt.Errorf("write LLVM module: %w", err)
	}

	if err := runTool(ctx, stderr, "llvm-as", llvmPath, "-o", bitcodePath); err != nil {
		return fmt.Errorf("LLVM verification failed: %w", err)
	}
	if err := runTool(ctx, stderr, "llc", "-filetype=obj", "-relocation-model=pic", "-o", objectPath, bitcodePath); err != nil {
		return fmt.Errorf("LLVM native code generation failed: %w", err)
	}
	linkerArgs, err := applicationLinkArgs(manifest, objectPath, manifest.RuntimeObject, tmpOutput)
	if err != nil {
		return err
	}
	link := exec.CommandContext(ctx, manifest.Linker, linkerArgs...)
	link.Stderr = stderr
	if err := link.Run(); err != nil {
		return fmt.Errorf("native linker failed: %w", err)
	}
	if info, err := os.Stat(tmpOutput); err != nil || info.IsDir() {
		return fmt.Errorf("linker did not produce the executable %s", tmpOutput)
	}
	if err := replaceFile(tmpOutput, output); err != nil {
		return fmt.Errorf("install executable: %w", err)
	}
	_, _ = fmt.Fprintf(stdout, "wolf-native: built %s\n", output)
	return nil
}

func defaultCompilerPath() string {
	name := "main"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join("wolf_out", name)
}

func readManifest(path string) (toolchainManifest, error) {
	var manifest toolchainManifest
	data, err := os.ReadFile(path)
	if err != nil {
		return manifest, fmt.Errorf("read bootstrap manifest %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("parse bootstrap manifest %s: %w", path, err)
	}
	if manifest.Version != 1 || manifest.Linker == "" || manifest.RuntimeObject == "" || len(manifest.LinkArgs) == 0 {
		return manifest, fmt.Errorf("bootstrap manifest %s is incomplete or unsupported", path)
	}
	manifestDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return manifest, fmt.Errorf("resolve bootstrap manifest directory: %w", err)
	}
	resolve := func(value string) string {
		if value == "" || filepath.IsAbs(value) {
			return value
		}
		return filepath.Join(manifestDir, value)
	}
	manifest.Compiler = resolve(manifest.Compiler)
	manifest.RuntimeObject = resolve(manifest.RuntimeObject)
	return manifest, nil
}

func applicationLinkArgs(manifest toolchainManifest, objectPath, runtimePath, outputPath string) ([]string, error) {
	args := append([]string(nil), manifest.LinkArgs...)
	outputReplaced := false
	objectReplaced := false
	runtimeReplaced := false
	for i := 0; i < len(args); i++ {
		if args[i] == "-o" && i+1 < len(args) {
			args[i+1] = outputPath
			outputReplaced = true
			i++
			continue
		}
		if args[i] == "<output>" {
			args[i] = outputPath
			outputReplaced = true
			continue
		}
		if args[i] == "<object>" || filepath.Base(args[i]) == "main.o" {
			args[i] = objectPath
			objectReplaced = true
			continue
		}
		if args[i] == "<runtime>" || filepath.Base(args[i]) == filepath.Base(manifest.RuntimeObject) {
			args[i] = runtimePath
			runtimeReplaced = true
		}
	}
	if !outputReplaced || !objectReplaced || !runtimeReplaced {
		return nil, errors.New("bootstrap link manifest lacks replaceable output, main.o, or runtime arguments")
	}
	return args, nil
}

func runTool(ctx context.Context, stderr io.Writer, name string, args ...string) error {
	path, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("required tool %q not found on PATH", name)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func replaceFile(source, destination string) error {
	if runtime.GOOS == "windows" {
		if err := os.Remove(destination); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(source, destination)
}
