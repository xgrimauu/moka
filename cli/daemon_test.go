package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkerProtocolRoundTrip(t *testing.T) {
	options := []string{"-d", "/tmp/dir with spaces/out", "-encoding", "UTF-8"}
	files := []string{"/tmp/dir with spaces/Hello.java"}
	request := encodeCompileRequest(options, files)
	if !strings.HasPrefix(request, "COMPILE 4 ") || !strings.HasSuffix(request, "\n") {
		t.Fatalf("unexpected encoded request: %q", request)
	}

	diagnostics := "Hello.java:3: error: ';' expected\n        System.out.println(\"hi\")\n                                ^\n"
	line := fmt.Sprintf("ERR 12 %s", base64.StdEncoding.EncodeToString([]byte(diagnostics)))
	response, err := decodeCompileResponse(line)
	if err != nil {
		t.Fatalf("decodeCompileResponse: %v", err)
	}
	if response.OK || response.ElapsedMs != 12 || response.Diagnostics != diagnostics {
		t.Fatalf("unexpected decoded response: %+v", response)
	}
}

func TestStdioWorkerWarmCompilesAndErrorRecovery(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	worker, err := startStdioWorker(jdk, cacheDir)
	if err != nil {
		t.Fatalf("startStdioWorker: %v", err)
	}
	defer worker.Close()

	if err := worker.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	workDir := t.TempDir()
	sourcePath := filepath.Join(workDir, "Hello.java")

	var warmDuration time.Duration
	for i := 0; i < 6; i++ {
		outputDir := filepath.Join(workDir, fmt.Sprintf("out-%d", i))
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf("public class Hello { public static void main(String[] args) { System.out.println(\"v%d\"); } }\n", i)
		if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		compileStart := time.Now()
		response, err := worker.sendRequest(encodeCompileRequest([]string{"-d", outputDir, "-encoding", "UTF-8"}, []string{sourcePath}))
		elapsed := time.Since(compileStart)
		if err != nil {
			t.Fatalf("compile #%d transport error: %v", i, err)
		}
		if !response.OK {
			t.Fatalf("compile #%d failed: %s", i, response.Diagnostics)
		}
		if _, err := os.Stat(filepath.Join(outputDir, "Hello.class")); err != nil {
			t.Fatalf("compile #%d did not emit Hello.class: %v", i, err)
		}
		if i == 5 {
			warmDuration = elapsed
		}
	}
	t.Logf("warm worker compile #6 took %s", warmDuration)
	if warmDuration > 200*time.Millisecond {
		t.Fatalf("expected warm worker compile under 200ms, took %s", warmDuration)
	}

	// Syntax error must return OK=false with javac diagnostics and keep worker healthy.
	badOutputDir := filepath.Join(workDir, "out-bad")
	_ = os.MkdirAll(badOutputDir, 0o755)
	if err := os.WriteFile(sourcePath, []byte("public class Hello { invalid syntax }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badResponse, err := worker.sendRequest(encodeCompileRequest([]string{"-d", badOutputDir, "-encoding", "UTF-8"}, []string{sourcePath}))
	if err != nil {
		t.Fatalf("bad compile transport error: %v", err)
	}
	if badResponse.OK {
		t.Fatal("expected compilation failure for invalid syntax")
	}
	if !strings.Contains(badResponse.Diagnostics, "Hello.java") || !strings.Contains(badResponse.Diagnostics, "error:") {
		t.Fatalf("expected javac diagnostics, got %q", badResponse.Diagnostics)
	}

	// Worker must still compile cleanly after a failed compile.
	recoverOutputDir := filepath.Join(workDir, "out-recover")
	_ = os.MkdirAll(recoverOutputDir, 0o755)
	if err := os.WriteFile(sourcePath, []byte("public class Hello { public static void main(String[] a) {} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recoverResponse, err := worker.sendRequest(encodeCompileRequest([]string{"-d", recoverOutputDir, "-encoding", "UTF-8"}, []string{sourcePath}))
	if err != nil || !recoverResponse.OK {
		t.Fatalf("worker failed to recover: ok=%v err=%v diag=%s", recoverResponse.OK, err, recoverResponse.Diagnostics)
	}
}

func TestSocketDaemonEndToEndWhenAllowed(t *testing.T) {
	cacheDir := t.TempDir()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("skipping Unix socket daemon test in restricted environment: %v", err)
	}

	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	defer stopDaemon(jdk, cacheDir)

	workDir := t.TempDir()
	sourcePath := filepath.Join(workDir, "SocketTest.java")
	if err := os.WriteFile(sourcePath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v1\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	firstResult, err := compileTargetWithInputs(jdk, cacheDir, sourcePath, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("first compile: %v", err)
	}
	if !firstResult.UsedWorker {
		t.Fatal("expected first compile to use socket worker daemon")
	}

	status := getDaemonStatus(jdk, cacheDir)
	if !status.Running || status.PID <= 0 {
		t.Fatalf("expected daemon running, got %+v", status)
	}

	// Edit source and verify second compile reuses warm worker fast.
	if err := os.WriteFile(sourcePath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v2\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secondResult, err := compileTargetWithInputs(jdk, cacheDir, sourcePath, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("second compile: %v", err)
	}
	if !secondResult.UsedWorker || secondResult.CacheHit {
		t.Fatalf("expected warm worker miss compile, got %+v", secondResult)
	}
	t.Logf("socket daemon warm compile took %s", secondResult.Duration)

	stopped, err := stopDaemon(jdk, cacheDir)
	if err != nil || !stopped {
		t.Fatalf("stopDaemon: stopped=%v err=%v", stopped, err)
	}
}

func TestSocketDaemonAnswersOverlappingLintAndCompile(t *testing.T) {
	cacheDir := t.TempDir()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("skipping Unix socket daemon test in restricted environment: %v", err)
	}
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	defer stopDaemon(jdk, cacheDir)

	workDir := t.TempDir()
	rawSource := writeJavaFile(t, workDir, "Raw.java", "import java.util.List;\npublic class Raw { List raw; }\n")
	cleanSource := writeJavaFile(t, workDir, "Clean.java", "public class Clean { int value; }\n")
	lintOptions := []string{"-encoding", "UTF-8", "-Xlint:all", "-proc:none"}

	const rounds = 8
	failures := make(chan string, rounds*3)
	var requests sync.WaitGroup
	send := func(name, request string, check func(workerResponse) bool) {
		requests.Add(1)
		go func() {
			defer requests.Done()
			response, err := sendDaemonRequest(jdk, cacheDir, request)
			if err != nil || !check(response) {
				failures <- fmt.Sprintf("%s: ok=%v err=%v diagnostics=%s", name, response.OK, err, response.Diagnostics)
			}
		}()
	}
	for round := 0; round < rounds; round++ {
		outputDir := filepath.Join(workDir, fmt.Sprintf("out-%d", round))
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		send("lint Raw.java", encodeLintRequest(lintOptions, nil, []string{rawSource}), func(response workerResponse) bool {
			return response.OK && strings.Count(response.Diagnostics, `"rule":"rawtypes"`) == 1
		})
		send("lint Clean.java", encodeLintRequest(lintOptions, nil, []string{cleanSource}), func(response workerResponse) bool {
			return response.OK && response.Diagnostics == "[]"
		})
		send("compile Clean.java", encodeCompileRequest([]string{"-d", outputDir, "-encoding", "UTF-8"}, []string{cleanSource}), func(response workerResponse) bool {
			_, statErr := os.Stat(filepath.Join(outputDir, "Clean.class"))
			return response.OK && statErr == nil
		})
	}
	requests.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
}

func TestConcurrentRequestsFromOneProcessStartOneWorker(t *testing.T) {
	cacheDir := t.TempDir()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("skipping Unix socket daemon test in restricted environment: %v", err)
	}
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	defer stopDaemon(jdk, cacheDir)

	const callers = 48
	const probesPerCaller = 16
	failures := make(chan string, callers*(probesPerCaller+1))
	start := make(chan struct{})
	var calls sync.WaitGroup
	for caller := 0; caller < callers; caller++ {
		calls.Add(2)
		go func() {
			defer calls.Done()
			<-start
			for probe := 0; probe < probesPerCaller; probe++ {
				if err := probeUnixSockets(cacheDir); err != nil {
					failures <- fmt.Sprintf("probe: %v", err)
				}
			}
		}()
		go func() {
			defer calls.Done()
			<-start
			if _, err := ensureDaemonRunning(jdk, cacheDir); err != nil {
				failures <- fmt.Sprintf("ensureDaemonRunning: %v", err)
			}
		}()
	}
	close(start)
	calls.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}

	workers, _ := exec.Command("pgrep", "-f", workerSocketPath(cacheDir, jdk)).Output()
	if count := len(strings.Fields(string(workers))); count != 1 {
		t.Fatalf("expected exactly one worker for the cache, found %d", count)
	}
}
