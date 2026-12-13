package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"wolf/internal/compiler"
)

func selfHostCacheDir(t *testing.T) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	for _, root := range []string{"cmd/wolf", "internal", "runtime", "src/compiler"} {
		base := filepath.Join(repoRoot, root)
		err := filepath.WalkDir(base, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.Contains("|.go|.c|.h|.wolf|", "|"+filepath.Ext(path)+"|") {
				return nil
			}
			if filepath.Ext(path) == ".go" && strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			_, _ = io.WriteString(hash, filepath.ToSlash(rel)+"\x00")
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			_, _ = hash.Write(content)
			return nil
		})
		if err != nil {
			t.Fatalf("could not fingerprint self-host source %s: %v", root, err)
		}
	}
	for _, path := range []string{"go.mod", "go.sum"} {
		content, err := os.ReadFile(filepath.Join(repoRoot, path))
		if err != nil {
			t.Fatalf("could not fingerprint %s: %v", path, err)
		}
		_, _ = io.WriteString(hash, path+"\x00")
		_, _ = hash.Write(content)
	}
	// Local runs can reuse a content-keyed directory to resume expensive builds.
	// CI sets WOLF_SELFHOST_FRESH=1 so every hosted result starts with an empty,
	// uniquely named directory and cannot pass using an earlier A/B/C artifact.
	var cacheDir string
	if os.Getenv("WOLF_SELFHOST_FRESH") == "1" {
		runRoot := filepath.Join(repoRoot, ".wolf-cache", "runs")
		if err := os.MkdirAll(runRoot, 0755); err != nil {
			t.Fatalf("could not create fresh self-host run root: %v", err)
		}
		cacheDir, err = os.MkdirTemp(runRoot, "selfhost-")
		if err != nil {
			t.Fatalf("could not create fresh self-host run directory: %v", err)
		}
	} else {
		cacheDir = filepath.Join(repoRoot, ".wolf-cache", "selfhost", hex.EncodeToString(hash.Sum(nil)))
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatalf("could not create self-host cache: %v", err)
	}
	return cacheDir
}

func withEnvironment(base []string, overrides map[string]string) []string {
	result := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			result = append(result, entry)
			continue
		}
		if _, replaced := overrides[key]; !replaced {
			result = append(result, entry)
		}
	}
	for key, value := range overrides {
		result = append(result, key+"="+value)
	}
	return result
}

func goGuardedEnvironment(t *testing.T) []string {
	t.Helper()
	guardDir := t.TempDir()
	guardName := "go"
	guardBody := "#!/bin/sh\necho 'unexpected Go invocation' >&2\nexit 97\n"
	if runtime.GOOS == "windows" {
		guardName += ".cmd"
		guardBody = "@echo unexpected Go invocation 1>&2\r\n@exit /b 97\r\n"
	}
	if err := os.WriteFile(filepath.Join(guardDir, guardName), []byte(guardBody), 0700); err != nil {
		t.Fatalf("could not create Go invocation guard: %v", err)
	}
	return prependPath(os.Environ(), guardDir)
}

func testSelfHostHTTPRuntimeTargets(t *testing.T, nativeCompiler, manifestPath, repoRoot string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("API and CGI runtime integrations require POSIX runtime variants; Windows bootstrap cannot produce them yet")
	}

	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read self-host toolchain manifest: %v", err)
	}
	var runtimes struct {
		API string `json:"runtime_api_object"`
		CGI string `json:"runtime_cgi_object"`
	}
	if err := json.Unmarshal(manifestBytes, &runtimes); err != nil {
		t.Fatalf("decode self-host runtime variants: %v", err)
	}
	for name, path := range map[string]string{"API": runtimes.API, "CGI": runtimes.CGI} {
		if path == "" {
			t.Fatalf("bootstrap manifest has no %s runtime variant; inspect its bootstrap warnings for missing host dependencies", name)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("bootstrap manifest %s runtime is not present at %s: %v", name, path, err)
		}
	}

	tempDir := t.TempDir()
	portProbe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port for the API runtime test: %v", err)
	}
	port := portProbe.Addr().(*net.TCPAddr).Port
	if err := portProbe.Close(); err != nil {
		t.Fatalf("release the API runtime test port: %v", err)
	}

	sourceBytes, err := os.ReadFile(filepath.Join(repoRoot, "examples", "ubuntu_http_smoke", "main.wolf"))
	if err != nil {
		t.Fatalf("read standalone API smoke source: %v", err)
	}
	source := strings.Replace(string(sourceBytes), "18081", strconv.Itoa(port), 1)
	projectDir := filepath.Join(tempDir, "single-file-api")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("create isolated API project: %v", err)
	}
	sourcePath := filepath.Join(projectDir, "main.wolf")
	if err := os.WriteFile(sourcePath, []byte(source), 0600); err != nil {
		t.Fatalf("write isolated API source: %v", err)
	}
	client := &http.Client{Timeout: 2 * time.Second}

	t.Run("api_http_smoke", func(t *testing.T) {
		binary := filepath.Join(tempDir, "api-smoke")
		buildCtx, cancelBuild := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancelBuild()
		build := exec.CommandContext(buildCtx, nativeCompiler,
			"build", "--target", "api", "--manifest", manifestPath,
			"--project", projectDir, "--strict", "-o", binary, sourcePath,
		)
		build.Dir = tempDir
		buildOutput, err := build.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf-built API target failed: %v\n%s", err, buildOutput)
		}

		serverCtx, cancelServer := context.WithCancel(context.Background())
		defer cancelServer()
		server := exec.CommandContext(serverCtx, binary)
		server.Dir = projectDir
		var serverLog bytes.Buffer
		server.Stdout = &serverLog
		server.Stderr = &serverLog
		if err := server.Start(); err != nil {
			t.Fatalf("start Wolf-built API server: %v", err)
		}
		defer func() {
			cancelServer()
			if server.Process != nil {
				_ = server.Process.Kill()
			}
			_ = server.Wait()
		}()

		baseURL := "http://127.0.0.1:" + strconv.Itoa(port)
		deadline := time.Now().Add(20 * time.Second)
		var ready *http.Response
		for time.Now().Before(deadline) {
			ready, err = client.Get(baseURL + "/ready")
			if err == nil {
				break
			}
			if server.ProcessState != nil {
				t.Fatalf("Wolf-built API exited before opening its port: %v\n%s", server.ProcessState, serverLog.String())
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("Wolf-built API did not become ready: %v\n%s", err, serverLog.String())
		}
		readyBody, readErr := io.ReadAll(ready.Body)
		_ = ready.Body.Close()
		if readErr != nil || ready.StatusCode != http.StatusOK || !strings.Contains(string(readyBody), `"service":"wolf-ubuntu-smoke"`) {
			t.Fatalf("GET /ready returned %d %q (read error %v)", ready.StatusCode, readyBody, readErr)
		}
		health, err := client.Get(baseURL + "/health")
		if err != nil {
			t.Fatalf("GET /health failed: %v", err)
		}
		healthBody, readErr := io.ReadAll(health.Body)
		_ = health.Body.Close()
		if readErr != nil || health.StatusCode != http.StatusOK || !strings.Contains(string(healthBody), `"active_requests":`) {
			t.Fatalf("runtime GET /health returned %d %q (read error %v)", health.StatusCode, healthBody, readErr)
		}

		post, err := client.Post(baseURL+"/echo", "text/plain", strings.NewReader("hello from self-hosted Wolf"))
		if err != nil {
			t.Fatalf("POST /echo failed: %v", err)
		}
		postBody, readErr := io.ReadAll(post.Body)
		_ = post.Body.Close()
		if readErr != nil || post.StatusCode != http.StatusOK || !strings.Contains(string(postBody), "hello from self-hosted Wolf") {
			t.Fatalf("POST /echo returned %d %q (read error %v)", post.StatusCode, postBody, readErr)
		}

		notFound, err := client.Get(baseURL + "/no-such-route")
		if err != nil {
			t.Fatalf("GET /no-such-route failed: %v", err)
		}
		notFoundBody, readErr := io.ReadAll(notFound.Body)
		_ = notFound.Body.Close()
		if readErr != nil || notFound.StatusCode != http.StatusNotFound || !strings.Contains(string(notFoundBody), "not found") {
			t.Fatalf("unknown route returned %d %q (read error %v)", notFound.StatusCode, notFoundBody, readErr)
		}
	})

	t.Run("cgi_single_request_smoke", func(t *testing.T) {
		binary := filepath.Join(tempDir, "cgi-smoke")
		buildCtx, cancelBuild := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancelBuild()
		build := exec.CommandContext(buildCtx, nativeCompiler,
			"build", "--target", "cgi", "--manifest", manifestPath,
			"--project", projectDir, "--strict", "-o", binary, sourcePath,
		)
		build.Dir = tempDir
		buildOutput, err := build.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf-built CGI target failed: %v\n%s", err, buildOutput)
		}

		cgi := exec.CommandContext(buildCtx, binary)
		cgi.Dir = projectDir
		cgi.Env = withEnvironment(os.Environ(), map[string]string{
			"REQUEST_METHOD": "GET",
			"PATH_INFO":      "/ready",
			"QUERY_STRING":   "",
			"CONTENT_LENGTH": "0",
		})
		output, err := cgi.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf-built CGI process failed: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "Status: 200") || !strings.Contains(string(output), `"service":"wolf-ubuntu-smoke"`) {
			t.Fatalf("Wolf-built CGI response was unexpected:\n%s", output)
		}
	})
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func prependPath(env []string, prefix string) []string {
	result := make([]string, 0, len(env)+1)
	pathFound := false
	for _, entry := range env {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "PATH") {
			result = append(result, "PATH="+prefix+string(os.PathListSeparator)+parts[1])
			pathFound = true
			continue
		}
		result = append(result, entry)
	}
	if !pathFound {
		result = append(result, "PATH="+prefix)
	}
	return result
}

func requireNativeCompilerTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"llvm-as", "opt", "llc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s to compile Wolf integration fixtures", tool)
		}
	}
	for _, tool := range []string{"clang", "gcc", "cc", "clang-cl"} {
		if _, err := exec.LookPath(tool); err == nil {
			return
		}
	}
	t.Skip("requires a C compiler (clang, gcc, cc, or clang-cl) to compile Wolf integration fixtures")
}

func linkWolfCompilerFromLLVM(t *testing.T, ctx context.Context, llPath, outputPath, objectPath string, baseLinkArgs []string) {
	t.Helper()
	optimizedPath := objectPath + ".opt.ll"
	optimize := exec.CommandContext(ctx, "opt", "-O3", "-S", llPath, "-o", optimizedPath)
	if output, err := optimize.CombinedOutput(); err != nil {
		t.Fatalf("opt failed to optimize Wolf-emitted LLVM: %v\n%s", err, output)
	}
	compile := exec.CommandContext(ctx, "llc", "-filetype=obj", "-relocation-model=pic", "-o", objectPath, optimizedPath)
	if output, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("llc failed to compile optimized Wolf-emitted LLVM: %v\n%s", err, output)
	}
	linkArgs := append([]string(nil), baseLinkArgs...)
	for i := 0; i < len(linkArgs); i++ {
		if linkArgs[i] == "-o" && i+1 < len(linkArgs) {
			linkArgs[i+1] = outputPath
			continue
		}
		if filepath.Base(linkArgs[i]) == "main.o" {
			linkArgs[i] = objectPath
		}
		if filepath.Base(linkArgs[i]) == "wolf_runtime.o" {
			// Keep using the already-built, compiler-tool-compatible runtime object.
		}
	}
	link := exec.CommandContext(ctx, linkArgs[0], linkArgs[1:]...)
	if output, err := link.CombinedOutput(); err != nil {
		t.Fatalf("C linker failed to link Wolf-emitted compiler with the runtime: %v\n%s", err, output)
	}
}

func bootstrapLinkArgs(t *testing.T, buildOutput string, outputPath, objectPath string) []string {
	t.Helper()
	marker := "wolf: linker command: ["
	start := strings.Index(buildOutput, marker)
	if start < 0 {
		t.Fatalf("Go bootstrap output did not include its runtime linker command")
	}
	start += len(marker)
	end := strings.Index(buildOutput[start:], "]")
	if end < 0 {
		t.Fatalf("Go bootstrap linker command was not terminated")
	}
	args := strings.Fields(buildOutput[start : start+end])
	if len(args) == 0 {
		t.Fatal("Go bootstrap linker command was empty")
	}
	for i := 0; i < len(args); i++ {
		if args[i] == "-o" && i+1 < len(args) {
			args[i+1] = outputPath
			continue
		}
		if filepath.Base(args[i]) == "main.o" {
			args[i] = objectPath
		}
	}
	return args
}

func TestWolfTestCLI(t *testing.T) {
	requireNativeCompilerTools(t)
	// Build the wolf binary for testing
	binName := "wolf_test_bin"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", binName, ".")
	if err := cmd.Run(); err != nil {
		t.Fatalf("Failed to build wolf binary: %v", err)
	}
	// We'll test against e2e/testdata, but since the full e2e suite takes >2 mins,
	// let's test a specific directory if we have a small test suite, or just verify the
	// command actually invokes the tester and exits appropriately.
	// Since tester.Run requires actual tests, we can use internal/tester's own tests
	// if it had any .wolf files, but let's test it against a known failure to ensure
	// it bubbles up exit code 1, or just run it with --help.
	// Wait, we can test it against a mock directory with one passing test.

	testDir := t.TempDir()

	// Create a simple passing test
	passingTest := filepath.Join(testDir, "1_test.wolf")
	err := os.WriteFile(passingTest, []byte("func test_pass() {\nprint(\"pass\")\n}\n"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(testDir, "1_pass.out"), []byte("pass\n"), 0644)
	if err != nil {
		t.Fatal(err)
	}

	// Run with argument
	runCmd := exec.Command("./"+binName, "test", testDir)
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Expected tests to pass with argument, got error: %v\nOutput: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Tests: 1 passed, 0 failed") {
		t.Errorf("Expected 'Tests: 1 passed, 0 failed' in output, got: %s", string(out))
	}

	// Run with --dir flag
	runCmdFlag := exec.Command("./"+binName, "test", "--dir", testDir)
	outFlag, err := runCmdFlag.CombinedOutput()
	if err != nil {
		t.Fatalf("Expected tests to pass with --dir, got error: %v\nOutput: %s", err, string(outFlag))
	}
	if !strings.Contains(string(outFlag), "Tests: 1 passed, 0 failed") {
		t.Errorf("Expected 'Tests: 1 passed, 0 failed' in output, got: %s", string(outFlag))
	}

	// Create a failing test
	failingTest := filepath.Join(testDir, "2_fail_test.wolf")
	err = os.WriteFile(failingTest, []byte("func test_fail() {\nprint(\"fail\")\nassert(false, \"boom\")\n}\n"), 0644)
	if err != nil {
		t.Fatal(err)
	}

	// Run with argument (should fail now because 2_fail_test.wolf fails)
	runCmdFail := exec.Command("./"+binName, "test", testDir)
	outFail, errFail := runCmdFail.CombinedOutput()
	if errFail == nil {
		t.Fatalf("Expected tests to fail, but exited with 0. Output: %s", string(outFail))
	}
	if !strings.Contains(string(outFail), "Tests: 1 passed, 1 failed") {
		t.Errorf("Expected 'Tests: 1 passed, 1 failed' in output, got: %s", string(outFail))
	}
}

// TestSelfHostCompiler bootstraps the Wolf compiler with the Go CLI, then
// verifies that the resulting Wolf-native compiler can compile a Wolf program
// and emit structurally meaningful WIR.
func TestSelfHostCompiler(t *testing.T) {
	requireNativeCompilerTools(t)
	cacheDir := selfHostCacheDir(t)
	outDir := filepath.Join(cacheDir, "wolf_out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatalf("could not create self-host build directory: %v", err)
	}
	t.Setenv("BUILD_OUT_DIR", outDir)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// Build the stable launcher before bootstrapping A. The later application
	// build runs with a PATH guard that makes any Go compiler invocation fail.
	nativeLauncher := filepath.Join(outDir, "wolf-native")
	if runtime.GOOS == "windows" {
		nativeLauncher += ".exe"
	}
	launcherBuild := exec.Command("go", "build", "-o", nativeLauncher, "./cmd/wolf-native")
	launcherBuild.Dir = repoRoot
	if output, err := launcherBuild.CombinedOutput(); err != nil {
		t.Fatalf("could not build wolf-native launcher before compiler bootstrap: %v\n%s", err, output)
	}
	// 1. Build the wolf binary for testing (if not already built by previous test)
	binName := "wolf_test_bin"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", binName, ".")
	if err := cmd.Run(); err != nil {
		t.Fatalf("Failed to build wolf binary: %v", err)
	}

	// 2. Run the compiler on itself with --bootstrap (bypasses Go plugin autodiscovery)
	// Execute from repo root so autodiscovery finds all compiler modules in src/compiler
	buildLogPath := filepath.Join(cacheDir, "bootstrap-build.log")
	nativeCompiler := filepath.Join(outDir, "main")
	if runtime.GOOS == "windows" {
		nativeCompiler += ".exe"
	}
	runtimeObject := filepath.Join(outDir, "wolf_runtime.o")
	if !fileExists(nativeCompiler) || !fileExists(runtimeObject) || !fileExists(buildLogPath) {
		buildCmd := exec.Command(filepath.Join("cmd", "wolf", binName), "build", "src/compiler/main.wolf", "--bootstrap")
		buildCmd.Dir = "../.."
		out, err := buildCmd.CombinedOutput()
		if writeErr := os.WriteFile(buildLogPath, out, 0600); writeErr != nil {
			t.Fatalf("could not preserve bootstrap build output: %v", writeErr)
		}
		if err != nil {
			t.Fatalf("Self-hosting compilation failed with error: %v\nOutput: %s", err, string(out))
		}
	}
	out, err := os.ReadFile(buildLogPath)

	if err != nil {
		t.Fatalf("could not read preserved bootstrap build output: %v", err)
	}

	// 3. Verify compilation produced an executable, then use that executable as
	// a compiler. The output path is relative to the repository root (the build
	// command's working directory).
	if !strings.Contains(string(out), "wolf: built →") {
		t.Fatalf("Go bootstrap did not report a native compiler build. Output: %s", string(out))
	}
	if _, err := os.Stat(nativeCompiler); err != nil {
		t.Fatalf("Go bootstrap did not produce %s: %v", nativeCompiler, err)
	}

	// The fixture exercises variables, arithmetic, comparisons, and branches.
	// Run from the repository root so paths match the other native compiler
	// integration tests.
	fixtureCtx, cancelFixture := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelFixture()
	compileFixture := exec.CommandContext(fixtureCtx, nativeCompiler, "e2e/testdata/phase7_wir.wolf", "--dump-wir")
	compileFixture.Dir = "../.."
	wir, err := compileFixture.CombinedOutput()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on the WIR fixture: %v\nOutput: %s", err, string(wir))
	}
	for _, want := range []string{"func main()", "add i64", "cond_br"} {
		if !strings.Contains(string(wir), want) {
			t.Errorf("Wolf-native compiler WIR output is missing %q. Output: %s", want, string(wir))
		}
	}

	// LLVM mode is a stdout interface: its output must be valid .ll with no
	// phase banners mixed into the module. Verify the Wolf-built compiler's
	// output with LLVM's parser rather than checking only for suggestive text.
	compileLLVM := exec.CommandContext(fixtureCtx, nativeCompiler, "e2e/testdata/phase7_wir.wolf", "--emit-llvm")
	compileLLVM.Dir = "../.."
	llvmIR, err := compileLLVM.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed to emit LLVM IR: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(llvmIR)), "; ModuleID = '") {
		t.Fatalf("--emit-llvm stdout must start with LLVM module text; got: %.300s", llvmIR)
	}
	llPath := filepath.Join(t.TempDir(), "phase7.ll")
	bcPath := filepath.Join(t.TempDir(), "phase7.bc")
	if err := os.WriteFile(llPath, llvmIR, 0600); err != nil {
		t.Fatalf("could not write emitted LLVM IR: %v", err)
	}
	verifyLLVM := exec.CommandContext(fixtureCtx, "llvm-as", llPath, "-o", bcPath)
	if output, err := verifyLLVM.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM emitted by the Wolf-built compiler: %v\n%s", err, output)
	}

	logicSource := filepath.Join(t.TempDir(), "logical_ops.wolf")
	if err := os.WriteFile(logicSource, []byte("var $x = 1\nif ($x == 1 && $x == 2 || $x == 3) {\n    print(\"ok\")\n}\n"), 0600); err != nil {
		t.Fatalf("could not write logical operator fixture: %v", err)
	}
	logicCmd := exec.CommandContext(fixtureCtx, nativeCompiler, logicSource, "--emit-llvm", "--no-opt")
	logicCmd.Dir = "../.."
	logicLLVM, err := logicCmd.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on logical operator fixture: %v", err)
	}
	for _, want := range []string{"and i1", "or i1"} {
		if !strings.Contains(string(logicLLVM), want) {
			t.Errorf("LLVM for logical operators is missing %q. Output: %s", want, logicLLVM)
		}
	}
	logicLLPath := filepath.Join(t.TempDir(), "logical_ops.ll")
	logicBCPath := filepath.Join(t.TempDir(), "logical_ops.bc")
	if err := os.WriteFile(logicLLPath, logicLLVM, 0600); err != nil {
		t.Fatalf("could not write logical operator LLVM: %v", err)
	}
	verifyLogic := exec.CommandContext(fixtureCtx, "llvm-as", logicLLPath, "-o", logicBCPath)
	if output, err := verifyLogic.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM for logical operators: %v\n%s", err, output)
	}

	// Builtin string conversion must resolve to the declared runtime function
	// and pass the integer ABI value it expects, not emit an undefined @strval.
	strvalSource := filepath.Join(cacheDir, "strval_builtin.wolf")
	if err := os.WriteFile(strvalSource, []byte("func probe() {\n    var $text = strval(42)\n}\n"), 0600); err != nil {
		t.Fatalf("could not write strval fixture: %v", err)
	}
	strvalCmd := exec.CommandContext(fixtureCtx, nativeCompiler, strvalSource, "--emit-llvm", "--no-opt")
	strvalCmd.Dir = "../.."
	strvalLLVM, err := strvalCmd.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on strval fixture: %v", err)
	}
	if !strings.Contains(string(strvalLLVM), "declare ptr @wolf_strval(i64)") || !strings.Contains(string(strvalLLVM), "call ptr @wolf_strval(i64 ") {
		t.Fatalf("strval was not lowered to the runtime's typed integer conversion:\n%s", strvalLLVM)
	}
	strvalLLPath := filepath.Join(cacheDir, "strval_builtin.ll")
	strvalBCPath := filepath.Join(cacheDir, "strval_builtin.bc")
	if err := os.WriteFile(strvalLLPath, strvalLLVM, 0600); err != nil {
		t.Fatalf("could not write strval LLVM: %v", err)
	}
	verifyStrval := exec.CommandContext(fixtureCtx, "llvm-as", strvalLLPath, "-o", strvalBCPath)
	if output, err := verifyStrval.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM for strval: %v\n%s", err, output)
	}

	// Enum variants must keep the same string representation used by the Go
	// compiler. The Wolf compiler itself compares TokenType variants throughout
	// its parser, so lowering these as nil prevents generation B from parsing.
	enumSource := filepath.Join(cacheDir, "enum_access.wolf")
	if err := os.WriteFile(enumSource, []byte("enum TokenKind { VAR, DOLLAR_IDENT }\nfunc probe() {\n    var $kind = TokenKind::DOLLAR_IDENT\n}\n"), 0600); err != nil {
		t.Fatalf("could not write enum access fixture: %v", err)
	}
	enumCmd := exec.CommandContext(fixtureCtx, nativeCompiler, enumSource, "--emit-llvm", "--no-opt")
	enumCmd.Dir = "../.."
	enumLLVM, err := enumCmd.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on enum access fixture: %v", err)
	}
	if !strings.Contains(string(enumLLVM), "DOLLAR_IDENT") {
		t.Fatalf("Wolf LLVM lowering omitted the enum variant string:\n%s", enumLLVM)
	}
	enumLLPath := filepath.Join(cacheDir, "enum_access.ll")
	enumBCPath := filepath.Join(cacheDir, "enum_access.bc")
	if err := os.WriteFile(enumLLPath, enumLLVM, 0600); err != nil {
		t.Fatalf("could not write enum access LLVM: %v", err)
	}
	verifyEnum := exec.CommandContext(fixtureCtx, "llvm-as", enumLLPath, "-o", enumBCPath)
	if output, err := verifyEnum.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM for enum access: %v\n%s", err, output)
	}
	boolSource := filepath.Join(cacheDir, "bool_literal.wolf")
	if err := os.WriteFile(boolSource, []byte("func probe() {\n    var $flag = true\n    if ($flag) { print(\"ok\") }\n}\n"), 0600); err != nil {
		t.Fatalf("could not write boolean literal fixture: %v", err)
	}
	boolCmd := exec.CommandContext(fixtureCtx, nativeCompiler, boolSource, "--emit-llvm", "--no-opt")
	boolCmd.Dir = "../.."
	boolLLVM, err := boolCmd.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on boolean literal fixture: %v", err)
	}
	if !strings.Contains(string(boolLLVM), "zext i1") || !strings.Contains(string(boolLLVM), "call ptr @wolf_val_bool(i32 %") {
		t.Fatalf("boolean literal was not lowered through an explicit i32 boxed value:\n%s", boolLLVM)
	}
	boolLLPath := filepath.Join(cacheDir, "bool_literal.ll")
	boolBCPath := filepath.Join(cacheDir, "bool_literal.bc")
	if err := os.WriteFile(boolLLPath, boolLLVM, 0600); err != nil {
		t.Fatalf("could not write boolean literal LLVM: %v", err)
	}
	verifyBool := exec.CommandContext(fixtureCtx, "llvm-as", boolLLPath, "-o", boolBCPath)
	if output, err := verifyBool.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM for boolean literal: %v\n%s", err, output)
	}
	indexSource := filepath.Join(cacheDir, "index_assignment.wolf")
	if err := os.WriteFile(indexSource, []byte("func probe() {\n    var $scopes = {}\n    $scopes[\"0\"] = {}\n}\n"), 0600); err != nil {
		t.Fatalf("could not write index assignment fixture: %v", err)
	}
	indexCmd := exec.CommandContext(fixtureCtx, nativeCompiler, indexSource, "--emit-llvm", "--no-opt")
	indexCmd.Dir = "../.."
	indexLLVM, err := indexCmd.Output()
	if err != nil {
		t.Fatalf("Wolf-native compiler failed on index assignment fixture: %v", err)
	}
	if !strings.Contains(string(indexLLVM), "call void @wolf_index_set") {
		t.Fatalf("index assignment was not lowered through wolf_index_set:\n%s", indexLLVM)
	}
	indexLLPath := filepath.Join(cacheDir, "index_assignment.ll")
	indexBCPath := filepath.Join(cacheDir, "index_assignment.bc")
	if err := os.WriteFile(indexLLPath, indexLLVM, 0600); err != nil {
		t.Fatalf("could not write index assignment LLVM: %v", err)
	}
	verifyIndex := exec.CommandContext(fixtureCtx, "llvm-as", indexLLPath, "-o", indexBCPath)
	if output, err := verifyIndex.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected LLVM for index assignment: %v\n%s", err, output)
	}

	// Next, make the Wolf-built compiler lower its complete implementation
	// project to LLVM. This proves the self-compiler passes its own source
	// through the native backend; llvm-as checks LLVM syntax and verifier rules.
	// Go is blocked for all Wolf compiler generations and fixture compilation.
	noGoEnv := goGuardedEnvironment(t)
	selfCtx, cancelSelf := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancelSelf()
	selfLogPath := filepath.Join(filepath.Dir(outDir), "native-selfhost.log")
	selfLLPath := filepath.Join(filepath.Dir(outDir), "native-selfhost.ll")
	if !fileExists(selfLLPath) {
		compileSelf := exec.CommandContext(selfCtx,
			nativeCompiler,
			"src/compiler/main.wolf", "--project", "src/compiler", "--strict", "--emit-llvm", "--no-opt",
		)
		compileSelf.Dir = "../.."
		compileSelf.Env = noGoEnv
		selfLog, err := os.Create(selfLogPath)
		if err != nil {
			t.Fatalf("could not create self-host diagnostics log: %v", err)
		}
		compileSelf.Stdout = selfLog
		compileSelf.Stderr = selfLog
		err = compileSelf.Run()
		_ = selfLog.Close()
		selfLLVM, _ := os.ReadFile(selfLogPath)
		if err != nil {
			diagnostics := string(selfLLVM)
			if len(diagnostics) > 4000 {
				diagnostics = diagnostics[len(diagnostics)-4000:]
			}
			t.Fatalf("Wolf-native compiler failed to emit LLVM for its complete source project: %v\nDiagnostics log: %s\nLast output:\n%s", err, selfLogPath, diagnostics)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(selfLLVM)), "; ModuleID = '") {
			diagnostics := string(selfLLVM)
			if len(diagnostics) > 4000 {
				diagnostics = diagnostics[:4000]
			}
			t.Fatalf("whole-project --emit-llvm output is not a clean LLVM module; output begins:\n%s", diagnostics)
		}
		for _, want := range []string{"and i1", "or i1"} {
			if !strings.Contains(string(selfLLVM), want) {
				t.Errorf("whole-project LLVM is missing logical operator lowering %q", want)
			}
		}
		if err := os.WriteFile(selfLLPath, selfLLVM, 0600); err != nil {
			t.Fatalf("could not write self-hosted LLVM module: %v", err)
		}
	}
	selfLLVM, err := os.ReadFile(selfLLPath)
	if err != nil {
		t.Fatalf("could not read self-host LLVM module: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(selfLLVM)), "; ModuleID = '") {
		t.Fatal("cached self-host LLVM module is not a clean LLVM module")
	}
	for _, want := range []string{"and i1", "or i1"} {
		if !strings.Contains(string(selfLLVM), want) {
			t.Errorf("whole-project LLVM is missing logical operator lowering %q", want)
		}
	}
	selfBCPath := filepath.Join(filepath.Dir(outDir), "native-selfhost.bc")
	verifySelfLLVM := exec.CommandContext(selfCtx, "llvm-as", selfLLPath, "-o", selfBCPath)
	if output, err := verifySelfLLVM.CombinedOutput(); err != nil {
		moduleContext := ""
		if marker := strings.Index(string(output), ".ll:"); marker >= 0 {
			fields := strings.Split(string(output)[marker+4:], ":")
			if len(fields) >= 2 {
				if line, parseErr := strconv.Atoi(fields[0]); parseErr == nil {
					lines := strings.Split(string(selfLLVM), "\n")
					start := line - 8
					if start < 1 {
						start = 1
					}
					end := line + 6
					if end > len(lines) {
						end = len(lines)
					}
					for i := start; i <= end; i++ {
						moduleContext += strconv.Itoa(i) + ": " + lines[i-1] + "\n"
					}
				}
			}
		}
		t.Fatalf("llvm-as rejected LLVM emitted for the complete compiler project: %v\n%s\nLLVM context:\n%s", err, output, moduleContext)
	}

	// Bootstrap generation B directly from LLVM emitted by generation A. Reuse
	// the C runtime object produced by the Go bootstrap build; no Go compiler
	// participates in this compiler-generation step.
	if _, err := os.Stat(runtimeObject); err != nil {
		t.Fatalf("Go bootstrap did not leave the expected C runtime object: %v", err)
	}
	manifestPath := filepath.Join(outDir, "selfhost-toolchain.json")
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("Go bootstrap did not write the self-host toolchain manifest: %v", err)
	}
	cc := ""
	// Prefer Clang for the Unix application/runtime link path. Windows runners
	// may expose an unrelated LLVM installation ahead of MinGW headers, so use
	// UCRT GCC first there.
	linkers := []string{"clang", "gcc", "cc"}
	if runtime.GOOS == "windows" {
		linkers = []string{"gcc", "clang", "cc"}
	}
	for _, candidate := range linkers {
		if path, err := exec.LookPath(candidate); err == nil {
			cc = path
			break
		}
	}
	if cc == "" {
		t.Fatal("no gcc, cc, or clang linker found for self-host bootstrap")
	}
	nativeB := filepath.Join(outDir, "wolf-selfhost-b")
	if runtime.GOOS == "windows" {
		nativeB += ".exe"
	}
	if !fileExists(nativeB + ".linked") {
		linkWolfCompilerFromLLVM(t, selfCtx, selfLLPath, nativeB, filepath.Join(outDir, "wolf-selfhost-b.o"),
			bootstrapLinkArgs(t, string(out), nativeB, filepath.Join(outDir, "wolf-selfhost-b.o")))
		if err := os.WriteFile(nativeB+".linked", []byte("ok"), 0600); err != nil {
			t.Fatalf("could not record generation B link completion: %v", err)
		}
	}

	// Generation B recompiles the complete Wolf compiler project to LLVM.
	// Assemble and link that result as generation C, then run C on a fixture.
	bLLVMPath := filepath.Join(filepath.Dir(outDir), "native-selfhost-b.ll")
	bLogPath := filepath.Join(filepath.Dir(outDir), "native-selfhost-b.log")
	if !fileExists(bLLVMPath) {
		compileB := exec.CommandContext(selfCtx, nativeB,
			"src/compiler/main.wolf", "--project", "src/compiler", "--strict", "--emit-llvm", "--no-opt",
		)
		compileB.Dir = "../.."
		compileB.Env = noGoEnv
		bLog, err := os.Create(bLogPath)
		if err != nil {
			t.Fatalf("could not create generation B diagnostics log: %v", err)
		}
		compileB.Stdout = bLog
		compileB.Stderr = bLog
		err = compileB.Run()
		_ = bLog.Close()
		bLLVM, _ := os.ReadFile(bLogPath)
		if err != nil {
			diagnostics := string(bLLVM)
			if len(diagnostics) > 4000 {
				diagnostics = diagnostics[len(diagnostics)-4000:]
			}
			t.Fatalf("generation B failed to compile the complete compiler project: %v\n%s", err, diagnostics)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(bLLVM)), "; ModuleID = '") {
			t.Fatalf("generation B did not emit a clean LLVM module; output begins:\n%.1000s", bLLVM)
		}
		if err := os.WriteFile(bLLVMPath, bLLVM, 0600); err != nil {
			t.Fatalf("could not write generation B LLVM module: %v", err)
		}
	}
	bLLVM, err := os.ReadFile(bLLVMPath)
	if err != nil {
		t.Fatalf("could not read generation B LLVM: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(bLLVM)), "; ModuleID = '") {
		t.Fatal("generation B LLVM is not a clean LLVM module")
	}
	bBCPath := filepath.Join(filepath.Dir(outDir), "native-selfhost-b.bc")
	verifyB := exec.CommandContext(selfCtx, "llvm-as", bLLVMPath, "-o", bBCPath)
	if output, err := verifyB.CombinedOutput(); err != nil {
		t.Fatalf("llvm-as rejected generation B LLVM: %v\n%s", err, output)
	}
	nativeC := filepath.Join(outDir, "wolf-selfhost-c")
	if runtime.GOOS == "windows" {
		nativeC += ".exe"
	}
	if !fileExists(nativeC + ".linked") {
		linkWolfCompilerFromLLVM(t, selfCtx, bLLVMPath, nativeC, filepath.Join(outDir, "wolf-selfhost-c.o"),
			bootstrapLinkArgs(t, string(out), nativeC, filepath.Join(outDir, "wolf-selfhost-c.o")))
		if err := os.WriteFile(nativeC+".linked", []byte("ok"), 0600); err != nil {
			t.Fatalf("could not record generation C link completion: %v", err)
		}
	}

	fixtureCtx, cancelC := context.WithTimeout(selfCtx, 3*time.Minute)
	defer cancelC()
	generations := []struct {
		name     string
		compiler string
	}{
		{name: "A", compiler: nativeCompiler},
		{name: "B", compiler: nativeB},
		{name: "C", compiler: nativeC},
	}
	conformanceCases := []struct {
		name, source, want string
		files              map[string]string
	}{
		{
			name: "control_flow",
			source: "var $n = 0\n" +
				"while ($n < 42) { $n = $n + 1 }\n" +
				"if ($n == 42) { print(\"control-flow-ok\") } else { print(\"control-flow-failed\") }\n",
			want: "control-flow-ok",
		},
		{
			name: "functions",
			source: "func add($x, $y) { return $x + $y }\n" +
				"if (add(19, 23) == 42) { print(\"functions-ok\") } else { print(\"functions-failed\") }\n",
			want: "functions-ok",
		},
		{
			name: "indexed_containers",
			source: "var $items = [10, 20]\n" +
				"$items[1] = 42\n" +
				"var $answer = {}\n" +
				"$answer[\"value\"] = $items[1]\n" +
				"print($answer[\"value\"])\n",
			want: "42",
		},
		{
			name: "nested_json_array_index",
			source: "var $manifest = wolf_json_decode(\"{\\\"segments\\\":[\\\"-g\\\",\\\"-pthread\\\"]}\")\n" +
				"var $segments = $manifest[\"segments\"]\n" +
				"print($segments[0])\n",
			want: "-g",
		},
		{
			name: "classes",
			source: "class Point {\n" +
				"  $x: int\n" +
				"  $y: int\n" +
				"  public func __construct($x: int, $y: int) {\n" +
				"    $this->x = $x\n    $this->y = $y\n  }\n" +
				"  public func display() {\n" +
				"    if ($this->x == \"5\" && $this->y == \"10\") {\n" +
				"      print(\"class-ok\")\n    } else {\n" +
				"      print(\"class-failed\")\n    }\n  }\n" +
				"}\n" +
				"var $p = new Point(5, 10)\n$p->display()\n",
			want: "class-ok",
		},
		{
			name: "enums",
			source: "enum Status { Active, Inactive }\n" +
				"var $state = Status::Active\n" +
				"if ($state == Status::Active) { print(\"enum-ok\") } else { print(\"enum-failed\") }\n",
			want: "enum-ok",
		},
		{
			name: "match",
			source: "var $value = 2\nmatch $value {\n" +
				"  1 => print(\"One\")\n" +
				"  2 => print(\"Two\")\n" +
				"  _ => print(\"Other\")\n" +
				"}\n",
			want: "Two",
		},
		{
			name:   "closure_value",
			source: "var $double = func($x) => $x * 2\nif ($double(21) == 42) { print(\"closure-ok\") } else { print(\"closure-failed\") }\n",
			want:   "closure-ok",
		},
		{
			name:   "closure_typed_parameter",
			source: "var $double = func($x: int) => $x * 2\nif ($double(21) == 42) { print(\"typed-closure-ok\") } else { print(\"typed-closure-failed\") }\n",
			want:   "typed-closure-ok",
		},
		{
			name:   "closure_capture_read",
			source: "var $factor = 2\nvar $double = func($x) => $x * $factor\nif ($double(21) == 42) { print(\"capture-read-ok\") } else { print(\"capture-read-failed\") }\n",
			want:   "capture-read-ok",
		},
		{
			name:   "closure_typed_capture",
			source: "var $factor: int = 2\nvar $double = func($x: int) => $x * $factor\nif ($double(21) == 42) { print(\"typed-capture-ok\") } else { print(\"typed-capture-failed\") }\n",
			want:   "typed-capture-ok",
		},
		{
			name: "closure_capture_mutation",
			source: "var $total = 40\n" +
				"var $add = func($amount) {\n$total = $total + $amount\nreturn $total\n}\n" +
				"if ($add(1) == 41 && $add(1) == 42) { print(\"capture-mutation-ok\") } else { print(\"capture-mutation-failed\") }\n",
			want: "capture-mutation-ok",
		},
		{
			name: "closure_escaping_capture",
			source: "func make_greeter($greeting) {\nreturn func($name) => $greeting .. $name\n}\n" +
				"var $greet = make_greeter(\"hello, \")\n" +
				"if ($greet(\"Wolf\") == \"hello, Wolf\") { print(\"escaping-capture-ok\") } else { print(\"escaping-capture-failed\") }\n",
			want: "escaping-capture-ok",
		},
		{
			name: "closure_nested_capture",
			source: "func make_prefix($prefix) {\nreturn func($middle) => func($suffix) => $prefix .. $middle .. $suffix\n}\n" +
				"var $with_prefix = make_prefix(\"a-\")\n" +
				"var $with_middle = $with_prefix(\"b-\")\n" +
				"if ($with_middle(\"c\") == \"a-b-c\") { print(\"nested-capture-ok\") } else { print(\"nested-capture-failed\") }\n",
			want: "nested-capture-ok",
		},
		{
			name:   "project_import",
			source: "import \"./answer\"\nif (answer() == 42) { print(\"import-ok\") } else { print(\"import-failed\") }\n",
			want:   "import-ok",
			files: map[string]string{
				"answer.wolf": "func answer() {\nreturn 42\n}\n",
			},
		},
		{
			name: "diamond_import",
			source: "import \"./left\"\nimport \"./right\"\n" +
				"if (intval(left_value()) + intval(right_value()) == 42) { print(\"diamond-import-ok\") } else { print(\"diamond-import-failed\") }\n",
			want: "diamond-import-ok",
			files: map[string]string{
				"left.wolf":   "import \"./shared\"\nfunc left_value() {\nreturn shared_value()\n}\n",
				"right.wolf":  "import \"./shared\"\nfunc right_value() {\nreturn shared_value() + 2\n}\n",
				"shared.wolf": "func shared_value() {\nreturn 20\n}\n",
			},
		},
	}
	for _, fixture := range conformanceCases {
		fixtureDir := filepath.Join(filepath.Dir(outDir), "conformance", fixture.name)
		if err := os.MkdirAll(fixtureDir, 0755); err != nil {
			t.Fatalf("could not create %s conformance directory: %v", fixture.name, err)
		}
		fixtureSource := filepath.Join(fixtureDir, fixture.name+".wolf")
		if err := os.WriteFile(fixtureSource, []byte(fixture.source), 0600); err != nil {
			t.Fatalf("could not write %s conformance fixture: %v", fixture.name, err)
		}
		for name, source := range fixture.files {
			if err := os.WriteFile(filepath.Join(fixtureDir, name), []byte(source), 0600); err != nil {
				t.Fatalf("could not write %s dependency %s: %v", fixture.name, name, err)
			}
		}

		goCompiler := compiler.New()
		goCompiler.ProjectRoot = fixtureDir
		goCompiler.DisablePlugins = true
		goResult, err := goCompiler.Compile(fixture.source, fixtureSource)
		if err != nil {
			t.Fatalf("Go bootstrap compiler rejected %s fixture: %v\n%s", fixture.name, err, strings.Join(goResult.Errors, "\n"))
		}
		outputs := map[string]string{}
		compileAndRun := func(generation, ll string) string {
			t.Helper()
			if !strings.Contains(ll, "define ") {
				t.Fatalf("%s emitted no LLVM function for %s fixture:\n%.600s", generation, fixture.name, ll)
			}
			stem := "conformance-" + fixture.name + "-" + generation
			llPath := filepath.Join(filepath.Dir(outDir), stem+".ll")
			bcPath := filepath.Join(filepath.Dir(outDir), stem+".bc")
			if err := os.WriteFile(llPath, []byte(ll), 0600); err != nil {
				t.Fatalf("could not write %s LLVM: %v", generation, err)
			}
			verify := exec.CommandContext(fixtureCtx, "llvm-as", llPath, "-o", bcPath)
			if output, err := verify.CombinedOutput(); err != nil {
				t.Fatalf("llvm-as rejected %s LLVM for %s: %v\n%s", generation, fixture.name, err, output)
			}
			exePath := filepath.Join(outDir, stem)
			if runtime.GOOS == "windows" {
				exePath += ".exe"
			}
			objectPath := filepath.Join(outDir, stem+".o")
			linkWolfCompilerFromLLVM(t, fixtureCtx, llPath, exePath, objectPath,
				bootstrapLinkArgs(t, string(out), exePath, objectPath))
			runFixture := exec.CommandContext(fixtureCtx, exePath)
			runFixture.Dir = "../.."
			runFixture.Env = noGoEnv
			output, err := runFixture.CombinedOutput()
			if err != nil {
				t.Fatalf("%s %s fixture failed at runtime: %v\n%s", generation, fixture.name, err, output)
			}
			return strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n"))
		}
		outputs["Go"] = compileAndRun("Go", goResult.LLVMSource)
		for _, generation := range generations {
			compileFixture := exec.CommandContext(fixtureCtx, generation.compiler, fixtureSource, "--project", fixtureDir, "--emit-llvm", "--no-opt")
			compileFixture.Dir = "../.."
			compileFixture.Env = noGoEnv
			fixtureLLVM, err := compileFixture.Output()
			if err != nil {
				t.Fatalf("generation %s failed to compile %s fixture: %v", generation.name, fixture.name, err)
			}
			outputs[generation.name] = compileAndRun(generation.name, string(fixtureLLVM))
		}
		for generation, observed := range outputs {
			if observed != fixture.want {
				t.Errorf("%s compiler produced wrong output for %s: got %q, want %q", generation, fixture.name, observed, fixture.want)
			}
		}
	}

	// This is also the optimizer termination regression: default optimization
	// must complete promptly and preserve the fixture's behavior.
	t.Run("optimized_build_terminates_and_runs_without_go", func(t *testing.T) {
		// Exercise the public build launcher with the Wolf-built compiler. A fake
		// Go executable at the front of PATH makes the no-Go application-build
		// requirement observable on both Unix and Windows.
		launcherFixtureDir := filepath.Join(filepath.Dir(outDir), "conformance", "control_flow")
		launcherFixture := filepath.Join(launcherFixtureDir, "control_flow.wolf")
		launcherEnv := goGuardedEnvironment(t)
		launcherOutput := filepath.Join(outDir, "wolf-native-app")
		if runtime.GOOS == "windows" {
			launcherOutput += ".exe"
		}
		if err := os.Remove(launcherOutput); err != nil && !os.IsNotExist(err) {
			t.Fatalf("could not clear output to exercise a clean build: %v", err)
		}
		launcherCtx, cancelLauncher := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelLauncher()
		launcherCmd := exec.CommandContext(launcherCtx, nativeLauncher,
			"build", "--compiler", nativeCompiler, "--manifest", manifestPath,
			"--project", launcherFixtureDir, "--strict", "-o", launcherOutput, launcherFixture,
		)
		launcherCmd.Dir = repoRoot
		launcherCmd.Env = launcherEnv
		if output, err := launcherCmd.CombinedOutput(); err != nil {
			if launcherCtx.Err() != nil {
				t.Fatalf("optimized Wolf-native build did not terminate within 30 seconds: %v", launcherCtx.Err())
			}
			t.Fatalf("wolf-native could not build the representative application without Go: %v\n%s", err, output)
		}
		appCmd := exec.CommandContext(launcherCtx, launcherOutput)
		appOutput, err := appCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wolf-native application failed at runtime: %v\n%s", err, appOutput)
		}
		if got := strings.TrimSpace(strings.ReplaceAll(string(appOutput), "\r\n", "\n")); got != "control-flow-ok" {
			t.Fatalf("wolf-native application produced %q, want %q", got, "control-flow-ok")
		}

		calculatorSource := filepath.Join(repoRoot, "examples", "calculator", "main.wolf")
		calculatorOutput := filepath.Join(outDir, "wolf-calculator")
		if runtime.GOOS == "windows" {
			calculatorOutput += ".exe"
		}
		for _, path := range []string{calculatorOutput, filepath.Join(outDir, "wolf-calculator.ll"), filepath.Join(outDir, "wolf-calculator.o")} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatalf("could not clear calculator output %s for a clean build: %v", path, err)
			}
		}
		calculatorCtx, cancelCalculator := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCalculator()
		calculatorBuild := exec.CommandContext(calculatorCtx, nativeCompiler,
			calculatorSource, "--project", filepath.Dir(calculatorSource), "--strict", "--emit-llvm",
		)
		calculatorBuild.Dir = repoRoot
		calculatorBuild.Env = launcherEnv
		calculatorLLVM, err := calculatorBuild.Output()
		if err != nil {
			if calculatorCtx.Err() != nil {
				t.Fatalf("optimized calculator build did not terminate within 30 seconds: %v", calculatorCtx.Err())
			}
			if exitErr, ok := err.(*exec.ExitError); ok {
				t.Fatalf("Wolf-built compiler could not compile the calculator without Go: %v\n%s", err, exitErr.Stderr)
			}
			t.Fatalf("Wolf-built compiler could not compile the calculator without Go: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(string(calculatorLLVM)), "; ModuleID = '") {
			t.Fatalf("Wolf-built compiler did not emit calculator LLVM:\n%.500s", calculatorLLVM)
		}
		calculatorLL := filepath.Join(outDir, "wolf-calculator.ll")
		calculatorObject := filepath.Join(outDir, "wolf-calculator.o")
		if err := os.WriteFile(calculatorLL, calculatorLLVM, 0600); err != nil {
			t.Fatalf("could not save calculator LLVM: %v", err)
		}
		linkWolfCompilerFromLLVM(t, calculatorCtx, calculatorLL, calculatorOutput, calculatorObject,
			bootstrapLinkArgs(t, string(out), calculatorOutput, calculatorObject))
		for _, calculation := range []struct{ left, operator, right, want string }{
			{"21", "+", "21", "42"},
			{"50", "-", "8", "42"},
			{"6", "*", "7", "42"},
			{"84", "/", "2", "42"},
		} {
			run := exec.CommandContext(calculatorCtx, calculatorOutput, calculation.left, calculation.operator, calculation.right)
			got, err := run.Output()
			if err != nil {
				if exitErr, ok := err.(*exec.ExitError); ok {
					t.Fatalf("calculator %s %s %s failed: %v\n%s", calculation.left, calculation.operator, calculation.right, err, exitErr.Stderr)
				}
				t.Fatalf("calculator could not run: %v", err)
			}
			if value := strings.TrimSpace(string(got)); value != calculation.want {
				t.Errorf("calculator %s %s %s returned %q, want %q", calculation.left, calculation.operator, calculation.right, value, calculation.want)
			}
		}

		// A failed rebuild must not replace the last known-good executable.
		knownGood, err := os.ReadFile(calculatorOutput)
		if err != nil {
			t.Fatalf("could not read known-good calculator before failure test: %v", err)
		}
		invalidDir := t.TempDir()
		invalidSource := filepath.Join(invalidDir, "invalid.wolf")
		if err := os.WriteFile(invalidSource, []byte("var $broken =\n"), 0600); err != nil {
			t.Fatalf("could not write invalid failure fixture: %v", err)
		}
		invalidBuild := exec.CommandContext(calculatorCtx, nativeLauncher,
			"build", "--compiler", nativeCompiler, "--manifest", manifestPath,
			"--project", invalidDir, "--strict", "-o", calculatorOutput, invalidSource,
		)
		invalidBuild.Dir = repoRoot
		invalidBuild.Env = launcherEnv
		if output, err := invalidBuild.CombinedOutput(); err == nil {
			t.Fatalf("wolf-native accepted invalid source; output:\n%s", output)
		}
		stillGood, err := os.ReadFile(calculatorOutput)
		if err != nil {
			t.Fatalf("failed rebuild removed the known-good calculator: %v", err)
		}
		if !bytes.Equal(stillGood, knownGood) {
			t.Fatal("failed rebuild modified the known-good calculator")
		}

		// Exercise Gate 2 through the Wolf compiler's own build command. This
		// fresh project does not pass through the Go launcher at all.
		wolfProject := t.TempDir()
		wolfSource := filepath.Join(wolfProject, "main.wolf")
		wolfOutput := filepath.Join(wolfProject, "wolf-build-driver")
		if runtime.GOOS == "windows" {
			wolfOutput += ".exe"
		}
		if err := os.WriteFile(wolfSource, []byte("print(\"wolf-build-driver-ok\")\n"), 0600); err != nil {
			t.Fatalf("could not write Wolf-owned build fixture: %v", err)
		}
		wolfBuildCtx, cancelWolfBuild := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelWolfBuild()
		wolfBuildCmd := exec.CommandContext(wolfBuildCtx, nativeCompiler,
			"build", "--manifest", manifestPath, "--project", wolfProject,
			"--strict", "-o", wolfOutput, wolfSource,
		)
		wolfBuildCmd.Dir = repoRoot
		wolfBuildCmd.Env = launcherEnv
		if output, err := wolfBuildCmd.CombinedOutput(); err != nil {
			if wolfBuildCtx.Err() != nil {
				t.Fatalf("Wolf-owned build command did not finish within 30 seconds: %v", wolfBuildCtx.Err())
			}
			t.Fatalf("Wolf-owned build command failed: %v\n%s", err, output)
		}
		wolfApp := exec.CommandContext(wolfBuildCtx, wolfOutput)
		wolfAppOutput, err := wolfApp.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf-owned build output failed at runtime: %v\n%s", err, wolfAppOutput)
		}
		if got := strings.TrimSpace(string(wolfAppOutput)); got != "wolf-build-driver-ok" {
			t.Fatalf("Wolf-owned application printed %q, want %q", got, "wolf-build-driver-ok")
		}
		wolfBuildAgain := exec.CommandContext(wolfBuildCtx, nativeCompiler,
			"build", "--manifest", manifestPath, "--project", wolfProject,
			"--strict", "-o", wolfOutput, wolfSource,
		)
		wolfBuildAgain.Dir = repoRoot
		wolfBuildAgain.Env = launcherEnv
		upToDateOutput, err := wolfBuildAgain.CombinedOutput()
		if err != nil {
			t.Fatalf("unchanged Wolf-owned rebuild failed: %v\n%s", err, upToDateOutput)
		}
		if !strings.Contains(string(upToDateOutput), "wolf: up to date →") {
			t.Fatalf("unchanged Wolf-owned rebuild did not report a cache hit:\n%s", upToDateOutput)
		}
		if err := os.WriteFile(wolfSource, []byte("print(\"wolf-build-driver-updated\")\n"), 0600); err != nil {
			t.Fatalf("could not update Wolf-owned build source: %v", err)
		}
		wolfBuildChanged := exec.CommandContext(wolfBuildCtx, nativeCompiler,
			"build", "--manifest", manifestPath, "--project", wolfProject,
			"--strict", "-o", wolfOutput, wolfSource,
		)
		wolfBuildChanged.Dir = repoRoot
		wolfBuildChanged.Env = launcherEnv
		changedBuildOutput, err := wolfBuildChanged.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf-owned rebuild after a source edit failed: %v\n%s", err, changedBuildOutput)
		}
		if strings.Contains(string(changedBuildOutput), "wolf: up to date →") {
			t.Fatalf("Wolf-owned build used a stale cache entry after a source edit:\n%s", changedBuildOutput)
		}
		wolfUpdatedApp := exec.CommandContext(wolfBuildCtx, wolfOutput)
		wolfUpdatedOutput, err := wolfUpdatedApp.CombinedOutput()
		if err != nil {
			t.Fatalf("rebuilt Wolf-owned application failed at runtime: %v\n%s", err, wolfUpdatedOutput)
		}
		if got := strings.TrimSpace(string(wolfUpdatedOutput)); got != "wolf-build-driver-updated" {
			t.Fatalf("source edit rebuilt app printed %q, want %q", got, "wolf-build-driver-updated")
		}
		knownGoodWolf, err := os.ReadFile(wolfOutput)
		if err != nil {
			t.Fatalf("could not read Wolf-owned build output: %v", err)
		}
		wolfFailureSource := filepath.Join(wolfProject, "invalid.wolf")
		if err := os.WriteFile(wolfFailureSource, []byte("var $broken =\n"), 0600); err != nil {
			t.Fatalf("could not write Wolf-owned failure fixture: %v", err)
		}
		wolfFailure := exec.CommandContext(wolfBuildCtx, nativeCompiler,
			"build", "--manifest", manifestPath, "--project", wolfProject,
			"--strict", "-o", wolfOutput, wolfFailureSource,
		)
		wolfFailure.Dir = repoRoot
		wolfFailure.Env = launcherEnv
		if output, err := wolfFailure.CombinedOutput(); err == nil {
			t.Fatalf("Wolf-owned build accepted invalid source; output:\n%s", output)
		}
		stillGoodWolf, err := os.ReadFile(wolfOutput)
		if err != nil || !bytes.Equal(knownGoodWolf, stillGoodWolf) {
			t.Fatalf("failed Wolf-owned rebuild changed or removed the prior executable: %v", err)
		}
		if err := os.Remove(wolfFailureSource); err != nil {
			t.Fatalf("could not remove intentionally invalid source before later builds: %v", err)
		}

		// Keep the cache invalidation matrix on the Wolf-owned compiler path.
		// The cache key must account for each input that can change compilation.
		runWolfBuild := func(label, compilerPath, manifest, project, source, output string, strict bool) string {
			args := []string{"build", "--manifest", manifest, "--project", project, "-o", output}
			if strict {
				args = append(args, "--strict")
			}
			args = append(args, source)
			cmd := exec.CommandContext(wolfBuildCtx, compilerPath, args...)
			cmd.Dir = repoRoot
			cmd.Env = launcherEnv
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", label, err, out)
			}
			return string(out)
		}
		assertCacheMiss := func(label, output string) {
			t.Helper()
			if strings.Contains(output, "wolf: up to date →") {
				t.Fatalf("%s reused a stale cache entry:\n%s", label, output)
			}
		}

		// Strictness is already part of the key; prove switching it changes the
		// result decision and that the new entry is then reusable.
		flagOutput := runWolfBuild("non-strict build", nativeCompiler, manifestPath, wolfProject, wolfSource, wolfOutput, false)
		assertCacheMiss("strictness flag change", flagOutput)
		flagHit := runWolfBuild("repeat non-strict build", nativeCompiler, manifestPath, wolfProject, wolfSource, wolfOutput, false)
		if !strings.Contains(flagHit, "wolf: up to date →") {
			t.Fatalf("same flags should reuse the cache:\n%s", flagHit)
		}

		// A manifest is content-addressed, not only path-addressed. Appending
		// legal JSON whitespace changes its bytes without changing its settings.
		manifestCopy := filepath.Join(wolfProject, "toolchain.json")
		manifestBytes, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("could not read bootstrap manifest for invalidation test: %v", err)
		}
		manifestBytes = append(manifestBytes, '\n')
		if err := os.WriteFile(manifestCopy, manifestBytes, 0600); err != nil {
			t.Fatalf("could not write copied bootstrap manifest: %v", err)
		}
		manifestMiss := runWolfBuild("manifest-changed build", nativeCompiler, manifestCopy, wolfProject, wolfSource, wolfOutput, false)
		assertCacheMiss("manifest content change", manifestMiss)
		manifestHit := runWolfBuild("repeat manifest build", nativeCompiler, manifestCopy, wolfProject, wolfSource, wolfOutput, false)
		if !strings.Contains(manifestHit, "wolf: up to date →") {
			t.Fatalf("unchanged manifest should reuse the cache:\n%s", manifestHit)
		}
		var targetManifestFields map[string]any
		if err := json.Unmarshal(manifestBytes, &targetManifestFields); err != nil {
			t.Fatalf("could not parse target manifest fixture: %v", err)
		}
		targetManifestFields["arch"] = "unsupported-test-architecture"
		targetManifestBytes, err := json.Marshal(targetManifestFields)
		if err != nil {
			t.Fatalf("could not encode mismatched target manifest: %v", err)
		}
		targetManifest := filepath.Join(wolfProject, "other-target.json")
		if err := os.WriteFile(targetManifest, targetManifestBytes, 0600); err != nil {
			t.Fatalf("could not write mismatched target manifest: %v", err)
		}
		beforeTargetFailure, err := os.ReadFile(wolfOutput)
		if err != nil {
			t.Fatalf("could not read output before target mismatch test: %v", err)
		}
		targetCmd := exec.CommandContext(wolfBuildCtx, nativeCompiler,
			"build", "--manifest", targetManifest, "--project", wolfProject,
			"-o", wolfOutput, wolfSource,
		)
		targetCmd.Dir = repoRoot
		targetCmd.Env = launcherEnv
		targetOutput, targetErr := targetCmd.CombinedOutput()
		if targetErr == nil || strings.Contains(string(targetOutput), "wolf: up to date →") || !strings.Contains(string(targetOutput), "toolchain manifest targets") {
			t.Fatalf("target change was not rejected before reusing a cache entry: %v\n%s", targetErr, targetOutput)
		}
		afterTargetFailure, err := os.ReadFile(wolfOutput)
		if err != nil || !bytes.Equal(beforeTargetFailure, afterTargetFailure) {
			t.Fatalf("target mismatch changed the last good executable: %v", err)
		}

		// Imported files are compiler inputs even when the main file is
		// unchanged. The program output proves both invalidation and semantics.
		// Keep this deliberately short: the native runtime's Windows directory
		// enumerator uses Win32 paths and test temp roots can hit MAX_PATH.
		importProject := filepath.Join(outDir, "i")
		if err := os.RemoveAll(importProject); err != nil {
			t.Fatalf("could not clear prior import-cache fixture: %v", err)
		}
		if err := os.MkdirAll(importProject, 0755); err != nil {
			t.Fatalf("could not create import-cache fixture: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(importProject) })
		importSource := filepath.Join(importProject, "main.wolf")
		importModule := filepath.Join(importProject, "helper.wolf")
		importOutput := filepath.Join(importProject, "import-app")
		if runtime.GOOS == "windows" {
			importOutput += ".exe"
		}
		if err := os.WriteFile(importModule, []byte("func helperValue() { return \"module-v1\" }\n"), 0600); err != nil {
			t.Fatalf("could not write imported Wolf module: %v", err)
		}
		if err := os.WriteFile(importSource, []byte("import \"./helper\"\nprint(helperValue())\n"), 0600); err != nil {
			t.Fatalf("could not write Wolf import fixture: %v", err)
		}
		importBuild := runWolfBuild("imported-module build", nativeCompiler, manifestPath, importProject, importSource, importOutput, true)
		assertCacheMiss("initial imported-module build", importBuild)
		importApp := exec.CommandContext(wolfBuildCtx, importOutput)
		importV1, err := importApp.CombinedOutput()
		if err != nil || strings.TrimSpace(string(importV1)) != "module-v1" {
			t.Fatalf("imported Wolf program did not print module-v1: %v\n%s", err, importV1)
		}
		if err := os.WriteFile(importModule, []byte("func helperValue() { return \"module-v2\" }\n"), 0600); err != nil {
			t.Fatalf("could not edit imported Wolf module: %v", err)
		}
		importChanged := runWolfBuild("imported-module rebuild", nativeCompiler, manifestPath, importProject, importSource, importOutput, true)
		assertCacheMiss("imported source change", importChanged)
		importApp = exec.CommandContext(wolfBuildCtx, importOutput)
		importV2, err := importApp.CombinedOutput()
		if err != nil || strings.TrimSpace(string(importV2)) != "module-v2" {
			t.Fatalf("editing the imported module did not update the executable: %v\n%s", err, importV2)
		}

		// Use a byte-for-byte copy at one stable path, then alter only bytes
		// appended after the executable image. The copied compiler still runs,
		// while its content hash must invalidate the app's cached build.
		compilerCopy := filepath.Join(wolfProject, "wolf-compiler")
		if runtime.GOOS == "windows" {
			compilerCopy += ".exe"
		}
		compilerBytes, err := os.ReadFile(nativeCompiler)
		if err != nil {
			t.Fatalf("could not read Wolf compiler for fingerprint test: %v", err)
		}
		if err := os.WriteFile(compilerCopy, compilerBytes, 0700); err != nil {
			t.Fatalf("could not copy Wolf compiler for fingerprint test: %v", err)
		}
		compilerOutput := filepath.Join(wolfProject, "compiler-fingerprint")
		if runtime.GOOS == "windows" {
			compilerOutput += ".exe"
		}
		firstCompilerBuild := runWolfBuild("compiler-fingerprint initial build", compilerCopy, manifestPath, wolfProject, wolfSource, compilerOutput, false)
		assertCacheMiss("initial compiler-fingerprint build", firstCompilerBuild)
		compilerBytes = append(compilerBytes, 0)
		if err := os.WriteFile(compilerCopy, compilerBytes, 0700); err != nil {
			t.Fatalf("could not change compiler fingerprint fixture: %v", err)
		}
		compilerChanged := runWolfBuild("compiler-fingerprint rebuild", compilerCopy, manifestPath, wolfProject, wolfSource, compilerOutput, false)
		assertCacheMiss("compiler binary content change", compilerChanged)

		// Force failures at each external build stage through executable stubs.
		// Reusing the real launcher as each stub keeps this portable across
		// Windows and Unix and exercises wolf_process_run's actual argv path.
		failureProject := filepath.Join(outDir, "f")
		if err := os.RemoveAll(failureProject); err != nil {
			t.Fatalf("could not clear build-failure fixture: %v", err)
		}
		if err := os.MkdirAll(failureProject, 0755); err != nil {
			t.Fatalf("could not create build-failure fixture: %v", err)
		}
		defer os.RemoveAll(failureProject)
		failureSource := filepath.Join(failureProject, "main.wolf")
		failureOutput := filepath.Join(failureProject, "known-good")
		stubSuffix := ""
		if runtime.GOOS == "windows" {
			failureOutput += ".exe"
			stubSuffix = ".exe"
		}
		if err := os.WriteFile(failureSource, []byte("print(\"known-good-build\")\n"), 0600); err != nil {
			t.Fatalf("could not write failure-path source: %v", err)
		}
		baselineOutput := runWolfBuild("failure-path baseline", nativeCompiler, manifestPath, failureProject, failureSource, failureOutput, true)
		assertCacheMiss("failure-path baseline", baselineOutput)
		knownGoodFailureOutput, err := os.ReadFile(failureOutput)
		if err != nil {
			t.Fatalf("could not read baseline executable for failure-path tests: %v", err)
		}
		knownGoodCacheKey, err := os.ReadFile(failureOutput + ".wolf-build-key")
		if err != nil {
			t.Fatalf("could not read baseline cache key for failure-path tests: %v", err)
		}
		if err := os.WriteFile(failureSource, []byte("print(\"must-not-publish\")\n"), 0600); err != nil {
			t.Fatalf("could not edit failure-path source: %v", err)
		}
		launcherBytes, err := os.ReadFile(nativeLauncher)
		if err != nil {
			t.Fatalf("could not read native launcher for failure stubs: %v", err)
		}
		stubRoot := filepath.Join(outDir, "stubs")
		if err := os.RemoveAll(stubRoot); err != nil {
			t.Fatalf("could not clear failure stubs: %v", err)
		}
		defer os.RemoveAll(stubRoot)
		failureCtx, cancelFailure := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancelFailure()
		failureStages := []struct {
			name, tool, diagnostic string
		}{
			{name: "LLVM verifier", tool: "llvm-as", diagnostic: "LLVM verification failed (llvm-as)"},
			{name: "LLVM code generator", tool: "llc", diagnostic: "native code generation failed (llc)"},
		}
		for _, stage := range failureStages {
			stubDir := filepath.Join(stubRoot, stage.tool)
			if err := os.MkdirAll(stubDir, 0755); err != nil {
				t.Fatalf("could not create %s stub directory: %v", stage.name, err)
			}
			stubPath := filepath.Join(stubDir, stage.tool+stubSuffix)
			if err := os.WriteFile(stubPath, launcherBytes, 0755); err != nil {
				t.Fatalf("could not write failing %s stub: %v", stage.name, err)
			}
			args := []string{"build", "--manifest", manifestPath, "--project", failureProject, "--strict", "-o", failureOutput, failureSource}
			cmd := exec.CommandContext(failureCtx, nativeCompiler, args...)
			cmd.Dir = repoRoot
			cmd.Env = prependPath(launcherEnv, stubDir)
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), stage.diagnostic) {
				t.Fatalf("%s failure was not reported as expected: %v\n%s", stage.name, err, output)
			}
			afterOutput, readErr := os.ReadFile(failureOutput)
			if readErr != nil || !bytes.Equal(knownGoodFailureOutput, afterOutput) {
				t.Fatalf("%s failure changed the known-good executable: %v", stage.name, readErr)
			}
			afterKey, readErr := os.ReadFile(failureOutput + ".wolf-build-key")
			if readErr != nil || !bytes.Equal(knownGoodCacheKey, afterKey) {
				t.Fatalf("%s failure changed the successful build key: %v", stage.name, readErr)
			}
		}

		// A linker failure is injected through a copied manifest. The source and
		// compiler are unchanged from the stage-failure cases, so the source edit
		// still guarantees a cache miss.
		linkStub := filepath.Join(stubRoot, "linker"+stubSuffix)
		if err := os.WriteFile(linkStub, launcherBytes, 0755); err != nil {
			t.Fatalf("could not write failing linker stub: %v", err)
		}
		var failingManifestFields map[string]any
		manifestForFailure, err := os.ReadFile(manifestPath)
		if err != nil || json.Unmarshal(manifestForFailure, &failingManifestFields) != nil {
			t.Fatalf("could not read bootstrap manifest for link failure injection: %v", err)
		}
		failingManifestFields["linker"] = linkStub
		failingManifestBytes, err := json.Marshal(failingManifestFields)
		if err != nil {
			t.Fatalf("could not encode failing-linker manifest: %v", err)
		}
		failingManifest := filepath.Join(failureProject, "failing-linker.json")
		if err := os.WriteFile(failingManifest, failingManifestBytes, 0600); err != nil {
			t.Fatalf("could not write failing-linker manifest: %v", err)
		}
		linkCmd := exec.CommandContext(failureCtx, nativeCompiler,
			"build", "--manifest", failingManifest, "--project", failureProject,
			"--strict", "-o", failureOutput, failureSource,
		)
		linkCmd.Dir = repoRoot
		linkCmd.Env = launcherEnv
		linkOutput, linkErr := linkCmd.CombinedOutput()
		if linkErr == nil || !strings.Contains(string(linkOutput), "native linker failed") {
			t.Fatalf("linker failure was not reported as expected: %v\n%s", linkErr, linkOutput)
		}
		afterLinkFailure, err := os.ReadFile(failureOutput)
		if err != nil || !bytes.Equal(knownGoodFailureOutput, afterLinkFailure) {
			t.Fatalf("linker failure changed the known-good executable: %v", err)
		}
		afterLinkKey, err := os.ReadFile(failureOutput + ".wolf-build-key")
		if err != nil || !bytes.Equal(knownGoodCacheKey, afterLinkKey) {
			t.Fatalf("linker failure changed the successful build key: %v", err)
		}
		semanticFailures := []struct {
			name, source, diagnostic string
		}{
			{name: "resolver", source: "print($missingName)\n", diagnostic: "resolve error:"},
			{name: "type checker", source: "var $x : int = \"not-an-int\"\n", diagnostic: "type error:"},
		}
		for _, failure := range semanticFailures {
			if err := os.WriteFile(failureSource, []byte(failure.source), 0600); err != nil {
				t.Fatalf("could not write %s failure fixture: %v", failure.name, err)
			}
			args := []string{"build", "--manifest", manifestPath, "--project", failureProject, "--strict", "-o", failureOutput, failureSource}
			cmd := exec.CommandContext(failureCtx, nativeCompiler, args...)
			cmd.Dir = repoRoot
			cmd.Env = launcherEnv
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(strings.ToLower(string(output)), strings.ToLower(failure.diagnostic)) {
				t.Fatalf("%s failure was not rejected as expected: %v\n%s", failure.name, err, output)
			}
			afterFailure, readErr := os.ReadFile(failureOutput)
			if readErr != nil || !bytes.Equal(knownGoodFailureOutput, afterFailure) {
				t.Fatalf("%s failure changed the known-good executable: %v", failure.name, readErr)
			}
			afterFailureKey, readErr := os.ReadFile(failureOutput + ".wolf-build-key")
			if readErr != nil || !bytes.Equal(knownGoodCacheKey, afterFailureKey) {
				t.Fatalf("%s failure changed the successful build key: %v", failure.name, readErr)
			}
		}

		// Install an isolated toolchain, then use it from an unrelated working
		// directory. This proves the manifest no longer depends on repo build paths.
		installPrefix := filepath.Join(outDir, "prefix")
		if err := os.RemoveAll(installPrefix); err != nil {
			t.Fatalf("could not clear prior installation fixture: %v", err)
		}
		installArgs := []string{"install", "--prefix", installPrefix, "--manifest", manifestPath}
		installCmd := exec.CommandContext(wolfBuildCtx, nativeCompiler, installArgs...)
		installCmd.Dir = repoRoot
		installCmd.Env = launcherEnv
		installOutput, err := installCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf compiler installation failed: %v\n%s", err, installOutput)
		}
		installedCompiler := filepath.Join(installPrefix, "bin", "wolf")
		installedManifest := filepath.Join(installPrefix, "lib", "wolf", "selfhost-toolchain.json")
		if runtime.GOOS == "windows" {
			installedCompiler += ".exe"
		}
		for _, installedPath := range []string{installedCompiler, installedManifest, filepath.Join(installPrefix, "lib", "wolf", "wolf_runtime.o")} {
			if _, err := os.Stat(installedPath); err != nil {
				t.Fatalf("install omitted %s: %v", installedPath, err)
			}
		}
		installedManifestText, err := os.ReadFile(installedManifest)
		if err != nil {
			t.Fatalf("could not read installed manifest: %v", err)
		}
		var installedPaths struct {
			Compiler      string   `json:"compiler"`
			RuntimeObject string   `json:"runtime_object"`
			LinkArgs      []string `json:"link_args"`
		}
		if err := json.Unmarshal(installedManifestText, &installedPaths); err != nil {
			t.Fatalf("installed manifest is invalid JSON: %v\n%s", err, installedManifestText)
		}
		installedRuntime := filepath.Join(installPrefix, "lib", "wolf", "wolf_runtime.o")
		expectedCompilerPath := "../../bin/wolf"
		if runtime.GOOS == "windows" {
			expectedCompilerPath += ".exe"
		}
		if installedPaths.Compiler != expectedCompilerPath || installedPaths.RuntimeObject != "wolf_runtime.o" {
			t.Fatalf("installed manifest paths were not relocated: compiler=%q runtime=%q", installedPaths.Compiler, installedPaths.RuntimeObject)
		}
		foundInstalledRuntime := false
		for _, arg := range installedPaths.LinkArgs {
			if arg == "<runtime>" || arg == "wolf_runtime.o" {
				foundInstalledRuntime = true
			}
			if arg == runtimeObject {
				t.Fatalf("installed linker arguments still point into the build directory: %s", arg)
			}
		}
		if !foundInstalledRuntime {
			t.Fatalf("installed linker arguments omit the relocated runtime object: %#v", installedPaths.LinkArgs)
		}
		installedFiles := []string{installedCompiler, installedManifest, installedRuntime}
		installedBytes := make([][]byte, len(installedFiles))
		for i, path := range installedFiles {
			installedBytes[i], err = os.ReadFile(path)
			if err != nil {
				t.Fatalf("could not snapshot installed file %s before failure injection: %v", path, err)
			}
		}
		duplicateInstallCtx, cancelDuplicateInstall := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelDuplicateInstall()
		duplicateInstall := exec.CommandContext(duplicateInstallCtx, installedCompiler,
			"install", "--prefix", installPrefix, "--manifest", installedManifest,
		)
		duplicateInstall.Dir = t.TempDir()
		duplicateInstall.Env = launcherEnv
		duplicateInstallOutput, duplicateInstallErr := duplicateInstall.CombinedOutput()
		if duplicateInstallErr == nil || !strings.Contains(string(duplicateInstallOutput), "destination already contains") {
			t.Fatalf("install conflict was not rejected safely: %v\n%s", duplicateInstallErr, duplicateInstallOutput)
		}
		for i, path := range installedFiles {
			afterFailedInstall, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(installedBytes[i], afterFailedInstall) {
				t.Fatalf("failed repeat install modified %s: %v", path, readErr)
			}
		}
		// Force the second publication move to fail: the runtime can be staged
		// and moved, but the compiler destination is an existing directory.
		// Install must roll the runtime back and leave the obstruction intact.
		// Keep this failure fixture unique per run so interrupted/repeated
		// self-host tests cannot inherit stale files from a prior publication.
		publicationPrefix := filepath.Join(t.TempDir(), "ip")
		publicationCompilerName := "wolf"
		if runtime.GOOS == "windows" {
			publicationCompilerName += ".exe"
		}
		publicationObstruction := filepath.Join(publicationPrefix, "bin", publicationCompilerName)
		if err := os.MkdirAll(publicationObstruction, 0755); err != nil {
			t.Fatalf("could not create install publication obstruction: %v", err)
		}
		obstructionSentinel := filepath.Join(publicationObstruction, "keep.txt")
		if err := os.WriteFile(obstructionSentinel, []byte("preserve-existing-directory"), 0600); err != nil {
			t.Fatalf("could not write install obstruction sentinel: %v", err)
		}
		publicationCtx, cancelPublication := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelPublication()
		publicationInstall := exec.CommandContext(publicationCtx, nativeCompiler,
			"install", "--prefix", publicationPrefix, "--manifest", manifestPath,
		)
		publicationInstall.Dir = repoRoot
		publicationInstall.Env = launcherEnv
		publicationOutput, publicationErr := publicationInstall.CombinedOutput()
		if publicationErr == nil || !strings.Contains(string(publicationOutput), "could not publish the complete toolchain") {
			t.Fatalf("install publication failure was not reported: %v\n%s", publicationErr, publicationOutput)
		}
		for _, partial := range []string{
			filepath.Join(publicationPrefix, "lib", "wolf", "wolf_runtime.o"),
			filepath.Join(publicationPrefix, "lib", "wolf", "selfhost-toolchain.json"),
		} {
			if _, err := os.Stat(partial); !os.IsNotExist(err) {
				t.Fatalf("failed install left partial file %s (stat error %v)", partial, err)
			}
		}
		if _, err := os.Stat(filepath.Join(publicationObstruction, "keep.txt")); err != nil {
			t.Fatalf("failed install damaged the pre-existing destination directory: %v", err)
		}
		// A package must keep working after its installation directory moves.
		relocatedPrefix := filepath.Join(outDir, "relocated-prefix")
		if err := os.Rename(installPrefix, relocatedPrefix); err != nil {
			t.Fatalf("could not relocate installed compiler bundle: %v", err)
		}
		installPrefix = relocatedPrefix
		installedCompiler = filepath.Join(installPrefix, "bin", "wolf")
		if runtime.GOOS == "windows" {
			installedCompiler += ".exe"
		}
		installedManifest = filepath.Join(installPrefix, "lib", "wolf", "selfhost-toolchain.json")
		installedRuntime = filepath.Join(installPrefix, "lib", "wolf", "wolf_runtime.o")

		installedProject := filepath.Join(outDir, "installed-project")
		if err := os.RemoveAll(installedProject); err != nil {
			t.Fatalf("could not clear installed-build fixture: %v", err)
		}
		if err := os.MkdirAll(installedProject, 0755); err != nil {
			t.Fatalf("could not create installed-build fixture: %v", err)
		}
		defer os.RemoveAll(installedProject)
		installedSource := filepath.Join(installedProject, "main.wolf")
		installedOutput := filepath.Join(installedProject, "installed-app")
		if runtime.GOOS == "windows" {
			installedOutput += ".exe"
		}
		if err := os.WriteFile(installedSource, []byte("print(\"installed-build-ok\")\n"), 0600); err != nil {
			t.Fatalf("could not write installed-build fixture: %v", err)
		}
		backupRuntime := runtimeObject + ".install-test-backup"
		if err := os.Rename(runtimeObject, backupRuntime); err != nil {
			t.Fatalf("could not hide bootstrap runtime for installed-build independence test: %v", err)
		}
		defer func() { _ = os.Rename(backupRuntime, runtimeObject) }()
		installedBuild := exec.CommandContext(wolfBuildCtx, installedCompiler,
			"build", "--manifest", installedManifest, "--project", installedProject,
			"--strict", "-o", installedOutput, installedSource,
		)
		installedBuild.Dir = t.TempDir()
		installedBuild.Env = launcherEnv
		installedBuildOutput, err := installedBuild.CombinedOutput()
		if err != nil {
			t.Fatalf("installed compiler could not build outside the checkout: %v\n%s", err, installedBuildOutput)
		}
		installedApp := exec.CommandContext(wolfBuildCtx, installedOutput)
		installedAppOutput, err := installedApp.CombinedOutput()
		if err != nil || strings.TrimSpace(string(installedAppOutput)) != "installed-build-ok" {
			t.Fatalf("installed build did not run correctly: %v\n%s", err, installedAppOutput)
		}

		// Clean is intentionally explicit: it removes only a named generated
		// executable and its cache key, never project source or configuration.
		cleanCmd := exec.CommandContext(wolfBuildCtx, installedCompiler, "clean", "--output", installedOutput)
		cleanCmd.Dir = t.TempDir()
		cleanCmd.Env = launcherEnv
		cleanOutput, err := cleanCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Wolf clean command failed: %v\n%s", err, cleanOutput)
		}
		for _, generated := range []string{installedOutput, installedOutput + ".wolf-build-key"} {
			if _, err := os.Stat(generated); !os.IsNotExist(err) {
				t.Fatalf("clean left generated output %s behind (stat error %v)", generated, err)
			}
		}
		if _, err := os.Stat(installedSource); err != nil {
			t.Fatalf("clean removed project source: %v", err)
		}

	})

	t.Run("api_and_cgi_runtime_targets", func(t *testing.T) {
		testSelfHostHTTPRuntimeTargets(t, nativeCompiler, manifestPath, repoRoot)
	})

	// Invalid input must be rejected consistently and must not produce a
	// successful LLVM module. This guards the compiler CLI's failure contract,
	// not just its valid-program semantics.
	diagnosticCases := []struct {
		name, source, wantDiagnostic string
	}{
		{name: "invalid_syntax", source: "var $x =\n", wantDiagnostic: "parse"},
		{name: "unresolved_name", source: "print($missing)\n", wantDiagnostic: "resolve"},
	}
	for _, fixture := range diagnosticCases {
		invalidDir := filepath.Join(filepath.Dir(outDir), "conformance", fixture.name)
		if err := os.MkdirAll(invalidDir, 0755); err != nil {
			t.Fatalf("could not create %s diagnostic directory: %v", fixture.name, err)
		}
		invalidSource := filepath.Join(invalidDir, fixture.name+".wolf")
		if err := os.WriteFile(invalidSource, []byte(fixture.source), 0600); err != nil {
			t.Fatalf("could not write %s diagnostic fixture: %v", fixture.name, err)
		}
		goCompiler := compiler.New()
		goCompiler.ProjectRoot = invalidDir
		goCompiler.DisablePlugins = true
		goCompiler.StrictMode = true
		if _, err := goCompiler.Compile(fixture.source, invalidSource); err == nil {
			t.Errorf("Go bootstrap compiler accepted %s diagnostic fixture", fixture.name)
		}
		for _, generation := range generations {
			invalidCtx, cancelInvalid := context.WithTimeout(context.Background(), 30*time.Second)
			invalidCmd := exec.CommandContext(invalidCtx, generation.compiler, invalidSource, "--project", invalidDir, "--strict", "--emit-llvm")
			invalidCmd.Dir = "../.."
			invalidCmd.Env = noGoEnv
			invalidOutput, err := invalidCmd.CombinedOutput()
			cancelInvalid()
			if err == nil {
				t.Errorf("generation %s accepted %s; output begins:\n%.400s", generation.name, fixture.name, invalidOutput)
				continue
			}
			if strings.Contains(string(invalidOutput), "ModuleID") {
				t.Errorf("generation %s emitted LLVM after rejecting %s", generation.name, fixture.name)
			}
			if !strings.Contains(strings.ToLower(string(invalidOutput)), fixture.wantDiagnostic) {
				t.Errorf("generation %s rejection did not identify %s: %.400s", generation.name, fixture.wantDiagnostic, invalidOutput)
			}
		}
	}
}
