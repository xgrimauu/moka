package main

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func execCLI(t *testing.T, cacheDir string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("MOKA_CACHE_DIR", cacheDir)
	t.Cleanup(func() {
		if jdk, err := detectJDK(); err == nil {
			_, _ = stopDaemon(jdk, cacheDir)
		}
	})
	var stdoutBuf, stderrBuf bytes.Buffer
	exitCode := runCLI(args, strings.NewReader(stdin), &stdoutBuf, &stderrBuf)
	return exitCode, stdoutBuf.String(), stderrBuf.String()
}

func writeJavaFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	filePath := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return filePath
}

func TestCLINewQuickstart(t *testing.T) {
	cacheDir := t.TempDir()
	t.Chdir(t.TempDir())
	const path = "Sam's apps/my-app"
	code, out, stderr := execCLI(t, cacheDir, "", "new", "--org", "com.example", path)
	if code != 0 || !strings.Contains(out, `moka run 'Sam'\''s apps/my-app'`) {
		t.Fatalf("new: out=%q err=%q", out, stderr)
	}
	m, ok, err := loadManifest(path)
	if err != nil || !ok || m.Name != "my-app" || m.Org != "com.example" || m.Java != 25 || m.Main != "Main" || !isExistingDir(filepath.Join(path, "src/test")) {
		t.Fatalf("unexpected project: manifest=%+v err=%v", m, err)
	}
	if code, out, stderr := execCLI(t, cacheDir, "", "run", path); code != 0 || strings.TrimSpace(out) != "Hello from my-app!" {
		t.Fatalf("run: code=%d out=%q err=%q", code, out, stderr)
	}
}

func TestCLIBuildRequiresJDK25(t *testing.T) {
	cacheDir := t.TempDir()
	t.Chdir(t.TempDir())
	writeJavaFile(t, ".", "src/test/ExampleTest.java", "class ExampleTest { void testExample() {} }")
	home := t.TempDir()
	t.Setenv("MOKA_JAVA_HOME", home)
	const macFix = `export MOKA_JAVA_HOME="$(/usr/libexec/java_home -F -v 25)"`
	hasHint := func(stderr string) bool {
		return strings.Contains(stderr, "set MOKA_JAVA_HOME") && strings.Contains(stderr, macFix) == (runtime.GOOS == "darwin")
	}
	if code, _, stderr := execCLI(t, cacheDir, "", "build"); code != 1 || !strings.Contains(stderr, "JDK 25 required") || !hasHint(stderr) {
		t.Fatalf("missing JDK: code=%d stderr=%q", code, stderr)
	}
	if err := os.Mkdir(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"java", "javac"} {
		if err := os.WriteFile(filepath.Join(home, "bin", tool), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"21.0.2", "26.0.1"} {
		writeJavaFile(t, home, "release", `JAVA_VERSION="`+version+`"`)
		for _, command := range []string{"build", "run", "lint", "test"} {
			code, _, stderr := execCLI(t, cacheDir, "", command)
			if code != 1 || !strings.Contains(stderr, "JDK 25 required, found "+version) || !hasHint(stderr) {
				t.Errorf("%s on %s: code=%d stderr=%q", command, version, code, stderr)
			}
		}
	}
}

func TestCLIInitExisting(t *testing.T) {
	cacheDir := t.TempDir()
	t.Chdir(t.TempDir())
	const original = "public class Main {}\n"
	main := writeJavaFile(t, "existing", "src/main/Main.java", original)
	if code, out, stderr := execCLI(t, cacheDir, "", "init", "existing", "--java", "17"); code != 0 || strings.Contains(out, "moka run") {
		t.Fatalf("init: out=%q err=%q", out, stderr)
	}
	if data, err := os.ReadFile(main); err != nil || string(data) != original {
		t.Fatalf("existing source changed: %q, %v", data, err)
	}
	if m, ok, err := loadManifest("existing"); err != nil || !ok || m.Name != "existing" || m.Java != 17 {
		t.Fatalf("unexpected manifest: %+v, %v", m, err)
	}
	if code, _, stderr := execCLI(t, cacheDir, "", "init"); code != 0 {
		t.Fatalf("init current directory: %s", stderr)
	}
	wd, _ := os.Getwd()
	if m, ok, err := loadManifest("."); err != nil || !ok || m.Name != filepath.Base(wd) {
		t.Fatalf("unexpected current directory manifest: %+v, %v", m, err)
	}
}

func TestCLIProjectNameOverride(t *testing.T) {
	cacheDir := t.TempDir()
	t.Chdir(t.TempDir())
	const name = `my "app"`
	if err := os.Mkdir("init-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"new", "init"} {
		dir := command + "-dir"
		if code, _, stderr := execCLI(t, cacheDir, "", command, "--java=17", dir, "--name", name, "--org", "com.example"); code != 0 {
			t.Fatalf("%s: %s", command, stderr)
		}
		if m, ok, err := loadManifest(dir); err != nil || !ok || m.Name != name || m.Java != 17 || m.Org != "com.example" {
			t.Fatalf("%s manifest: %+v, %v", command, m, err)
		}
		if code, out, stderr := execCLI(t, cacheDir, "", "run", dir); code != 0 || strings.TrimSpace(out) != `Hello from my "app"!` {
			t.Fatalf("run %s: code=%d out=%q err=%q", dir, code, out, stderr)
		}
	}
}

func TestCLIProjectErrors(t *testing.T) {
	cacheDir := t.TempDir()
	t.Chdir(t.TempDir())
	if err := os.Mkdir("empty", 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := writeJavaFile(t, "existing", "moka.toml", "# keep me")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"new"}, 2, "<path>"},
		{[]string{"new", "a", "b"}, 2, "one path"},
		{[]string{"init", "a", "b"}, 2, "one path"},
		{[]string{"init", ""}, 2, "<path>"},
		{[]string{"init", "--", "--name=missing"}, 1, "does not exist"},
		{[]string{"init", "empty", "--name"}, 2, "name"},
		{[]string{"new", "empty"}, 1, "already exists"},
		{[]string{"new", "existing"}, 1, "already exists"},
		{[]string{"init", "existing"}, 1, "moka.toml already exists"},
		{[]string{"init", "missing"}, 1, "moka new"},
		{[]string{"init", manifest}, 1, "not a directory"},
		{[]string{"new", "missing", "--name", "../escape"}, 2, "invalid project name"},
		{[]string{"init", "empty", "--name", `a\b`}, 2, "invalid project name"},
	} {
		if code, _, stderr := execCLI(t, cacheDir, "", tc.args...); code != tc.code || !strings.Contains(stderr, tc.want) {
			t.Errorf("%q: code=%d stderr=%q, want %d and %q", tc.args, code, stderr, tc.code, tc.want)
		}
	}
	if data, err := os.ReadFile(manifest); err != nil || string(data) != "# keep me" {
		t.Fatalf("manifest changed: %q, %v", data, err)
	}
	for _, path := range []string{"moka.toml", "missing", "empty/moka.toml", "existing/src"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("unexpected %s after failure: %v", path, err)
		}
	}
}

func TestCLIRunArgsStdinExitCodeAndCaching(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	source := `import java.io.*;
public class Echo {
    public static void main(String[] args) throws Exception {
        String in = new String(System.in.readAllBytes()).trim();
        System.out.println("in=" + in + " args=" + String.join(",", args) + " prop=" + System.getProperty("moka.k", ""));
        if (args.length > 0 && args[0].equals("--fail")) {
            System.exit(42);
        }
    }
}
`
	file := writeJavaFile(t, workDir, "dir with spaces/Echo.java", source)

	// Flags after filename must go to Echo.main, NOT moka.
	exitCode, stdout, stderr := execCLI(t, cacheDir, "hello-stdin\n", "run", "--timing", "--jvm-arg", "-Dmoka.k=val", file, "--help", "123")
	if exitCode != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", exitCode, stderr)
	}
	if strings.TrimSpace(stdout) != "in=hello-stdin args=--help,123 prop=val" {
		t.Fatalf("unexpected stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "moka: compile") {
		t.Fatalf("expected timing line on stderr, got %q", stderr)
	}

	// Second run must be a cache hit and propagate exit code 42.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "hi", "run", "--timing", file, "--fail")
	if exitCode != 42 {
		t.Fatalf("expected exit 42, got %d; stderr=%s", exitCode, stderr)
	}
	if !strings.Contains(stderr, "(cached)") {
		t.Fatalf("expected cached compile on second run, got %q", stderr)
	}
	if !strings.Contains(stdout, "args=--fail") {
		t.Fatalf("unexpected stdout: %q", stdout)
	}

	// Edit source -> must invalidate cache and run new code.
	edited := `public class Echo { public static void main(String[] args) { System.out.println("edited"); } }`
	writeJavaFile(t, workDir, "dir with spaces/Echo.java", edited)
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", file)
	if exitCode != 0 || strings.TrimSpace(stdout) != "edited" {
		t.Fatalf("expected edited output, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if strings.Contains(stderr, "(cached)") {
		t.Fatalf("expected cache miss after edit, got %q", stderr)
	}

	// --no-cache forces recompile even on unchanged file.
	exitCode, _, stderr = execCLI(t, cacheDir, "", "run", "--no-cache", "--timing", file)
	if exitCode != 0 || strings.Contains(stderr, "(cached)") {
		t.Fatalf("expected --no-cache to bypass cache, code=%d err=%q", exitCode, stderr)
	}
}

func TestCLIRunPackagedAndMultipleMains(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	source := `package com.demo.app;

class First {
    public static void main(String[] args) {
        System.out.println("first");
    }
}

class Second {
    public static void main(String[] args) {
        System.out.println("second");
    }
}
`
	file := writeJavaFile(t, workDir, "Multi.java", source)

	// Ambiguous without --main.
	exitCode, _, stderr := execCLI(t, cacheDir, "", "run", file)
	if exitCode == 0 || !strings.Contains(stderr, "multiple main classes") {
		t.Fatalf("expected ambiguity error, code=%d err=%q", exitCode, stderr)
	}

	// --main with simple name resolves into package com.demo.app.Second.
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", "--main", "Second", file)
	if exitCode != 0 || strings.TrimSpace(stdout) != "second" {
		t.Fatalf("expected second, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLIRunPreviewInstanceMain(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	source := `class SimpleMain {
    void main() {
        System.out.println("preview-main");
    }
}
`
	file := writeJavaFile(t, workDir, "SimpleMain.java", source)
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", "--enable-preview", file)
	if exitCode != 0 || strings.TrimSpace(stdout) != "preview-main" {
		t.Fatalf("expected preview-main, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLIRunErrors(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	// Syntax error.
	badFile := writeJavaFile(t, workDir, "Broken.java", "public class Broken { oops }")
	exitCode, _, stderr := execCLI(t, cacheDir, "", "run", badFile)
	if exitCode != 1 || !strings.Contains(stderr, "Broken.java") {
		t.Fatalf("expected compile error, code=%d err=%q", exitCode, stderr)
	}

	// Library class with no main.
	libFile := writeJavaFile(t, workDir, "Lib.java", "public class Lib { public static int add(int a, int b) { return a + b; } }")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "run", libFile)
	if exitCode != 1 || !strings.Contains(stderr, "no main method") {
		t.Fatalf("expected no main method error, code=%d err=%q", exitCode, stderr)
	}

	// Non-.java file.
	txtFile := writeJavaFile(t, workDir, "notes.txt", "hi")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "run", txtFile)
	if exitCode != 1 || !strings.Contains(stderr, "not a .java file") {
		t.Fatalf("expected .java extension error, code=%d err=%q", exitCode, stderr)
	}
}

func TestCLIBuildJarAndClassesDir(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	source := `package com.acme;
public class Greeter {
    public static void main(String[] args) {
        System.out.println("jar-ok:" + (args.length > 0 ? args[0] : "none"));
    }
}
`
	file := writeJavaFile(t, workDir, "Greeter.java", source)

	// Build JAR with -o AFTER filename (reordered flags).
	jarPath := filepath.Join(workDir, "out", "greeter.jar")
	exitCode, _, stderr := execCLI(t, cacheDir, "", "build", file, "-o", jarPath, "--timing")
	if exitCode != 0 {
		t.Fatalf("moka build jar failed: code=%d err=%s", exitCode, stderr)
	}

	// Verify JAR executes via java -jar.
	javaOutput, err := exec.Command(jdk.Java, "-jar", jarPath, "hello").CombinedOutput()
	if err != nil || strings.TrimSpace(string(javaOutput)) != "jar-ok:hello" {
		t.Fatalf("java -jar failed: err=%v out=%q", err, javaOutput)
	}

	// Verify JAR is byte-for-byte deterministic across rebuilds.
	firstJarBytes, err := os.ReadFile(jarPath)
	if err != nil {
		t.Fatal(err)
	}
	secondJarPath := filepath.Join(workDir, "out", "greeter2.jar")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "-o", secondJarPath, file)
	if exitCode != 0 {
		t.Fatalf("second build failed: %s", stderr)
	}
	secondJarBytes, err := os.ReadFile(secondJarPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstJarBytes, secondJarBytes) {
		t.Fatal("expected deterministic JAR bytes across builds")
	}

	// Build raw .class directory.
	classesOut := filepath.Join(workDir, "raw-classes")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "-o", classesOut, file)
	if exitCode != 0 {
		t.Fatalf("moka build classes dir failed: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(classesOut, "com", "acme", "Greeter.class")); err != nil {
		t.Fatalf("expected com/acme/Greeter.class: %v", err)
	}

	// Build library class (no main) succeeds without Main-Class in manifest.
	libFile := writeJavaFile(t, workDir, "MathUtil.java", "public class MathUtil { public static int dbl(int x) { return x * 2; } }")
	libJar := filepath.Join(workDir, "math.jar")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "-o", libJar, libFile)
	if exitCode != 0 {
		t.Fatalf("library jar build failed: %s", stderr)
	}
	zipReader, err := zip.OpenReader(libJar)
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	for _, entry := range zipReader.File {
		if entry.Name == "META-INF/MANIFEST.MF" {
			manifestReader, err := entry.Open()
			if err != nil {
				t.Fatal(err)
			}
			var manifestBuffer bytes.Buffer
			_, _ = manifestBuffer.ReadFrom(manifestReader)
			_ = manifestReader.Close()
			if strings.Contains(manifestBuffer.String(), "Main-Class:") {
				t.Fatalf("library jar should not contain Main-Class: %s", manifestBuffer.String())
			}
		}
	}
}

func TestCLICommandHelp(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("MOKA_JAVA_HOME", filepath.Join(dir, "missing-jdk"))
	t.Setenv("MOKA_CACHE_DIR", filepath.Join(dir, "cache"))
	for _, tc := range []struct {
		command, args string
		want          []string
	}{
		{"add", "[flags] <path|repo@ref|group:artifact:version>", []string{"moka add github.com/xgrimauu/moka-web@", "moka add --name moka-web ../moka-web\n", "moka add --test ", "--processor"}},
		{"run", "[flags] [file.java|app.jar|dir] [args...]", []string{"moka run Hello.java world", "moka run app.jar", "--jvm-arg", "--main"}},
		{"setup", "[--offline]", []string{"MOKA_JAVA_HOME", "--offline"}},
		{"build", "[flags] [file.java|dir]", []string{"moka build -o", "-o <path>", "--release"}},
		{"test", "[flags] [dir]", []string{"src/test", "void test*()", "moka test --filter", "--json", "--threads <N>", "--timing"}},
		{"lint", "[flags] [file.java|dir]", []string{"moka lint --file", "--strict"}},
		{"new", "[flags] <path>", []string{"moka new hello && moka run hello", "--java", "--org"}},
		{"init", "[flags] [path]", []string{"existing directory", "moka init .", "--name"}},
		{"deps", "[--json] [dir]", []string{"moka deps --json", "output dependencies as JSON"}},
		{"sync", "[dir]", []string{"moka.lock", "moka sync ."}},
		{"daemon", "<start|stop|status>", []string{"moka daemon status"}},
		{"version", "", []string{"detected JDK"}},
		{"clean", "[dir | --all-projects | --all]", []string{"build outputs of one project (default: current directory)", "Dependencies, other projects and the compiler worker stay", "--all-projects", "every project on this machine and stop the compiler worker", "moka clean --all\n", "also remove the downloaded dependencies"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runCLI([]string{"help", tc.command}, nil, &out, &stderr)
			usage := strings.TrimSpace("Usage: moka "+tc.command+" "+tc.args) + "\n"
			if code != 0 || stderr.Len() != 0 || !strings.HasPrefix(out.String(), usage) {
				t.Fatalf("help: code=%d out=%q err=%q", code, out.String(), stderr.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in:\n%s", want, out.String())
				}
			}
			var direct bytes.Buffer
			if code := runCLI([]string{tc.command, "--help"}, nil, &direct, &stderr); code != 0 || stderr.Len() != 0 || direct.String() != out.String() {
				t.Errorf("--help differs: code=%d out=%q err=%q", code, direct.String(), stderr.String())
			}
		})
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("help should leave the directory empty: entries=%v err=%v", entries, err)
	}
}

func TestCLIUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"help", "nonexistent"}, `moka help: unknown command "nonexistent"`},
		{[]string{"help", "run", "extra"}, "Usage: moka help"},
		{[]string{"build", "--unknown"}, "Usage: moka build"},
		{[]string{"run", "--unknown", "--help"}, "Usage: moka run"},
		{[]string{"daemon", "--unknown"}, "Usage: moka daemon"},
		{[]string{"version", "--unknown"}, "Usage: moka version"},
		{[]string{"clean", "--unknown"}, "Usage: moka clean [dir | --all-projects | --all]"},
		{[]string{"clean", "--all-projects", "."}, "moka clean: --all-projects and --all take no directory"},
		{[]string{"clean", ".", "--all"}, "moka clean: --all-projects and --all take no directory"},
		{[]string{"clean", "one", "two"}, "moka clean: expected at most one project directory"},
	} {
		var out, stderr bytes.Buffer
		code := runCLI(tc.args, nil, &out, &stderr)
		if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q: code=%d out=%q err=%q", tc.args, code, out.String(), stderr.String())
		}
	}
}

func TestCLICleanVersionHelpAndUnknown(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	file := writeJavaFile(t, workDir, "Hi.java", "public class Hi { public static void main(String[] a) {} }")
	if exitCode, _, stderr := execCLI(t, cacheDir, "", "run", file); exitCode != 0 {
		t.Fatalf("run failed: %s", stderr)
	}
	entries, err := os.ReadDir(filepath.Join(cacheDir, "builds"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected build cache entries, err=%v len=%d", err, len(entries))
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "clean", workDir)
	if exitCode != 2 || stdout != "" || !strings.Contains(stderr, "is not a project (no moka.toml)") || !strings.Contains(stderr, "`moka clean --all-projects`") {
		t.Fatalf("clean outside a project: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if remaining, err := os.ReadDir(filepath.Join(cacheDir, "builds")); err != nil || len(remaining) != len(entries) {
		t.Fatalf("clean outside a project must remove nothing, err=%v len=%d", err, len(remaining))
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "clean", "--all-projects")
	if exitCode != 0 || !strings.HasPrefix(stdout, "removed the build outputs of every project on this machine from "+cacheDir+"\n") {
		t.Fatalf("clean --all-projects failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "builds")); !os.IsNotExist(err) {
		t.Fatalf("expected builds dir deleted after clean --all-projects, err=%v", err)
	}

	if err := os.MkdirAll(filepath.Join(cacheDir, "deps"), 0o755); err != nil {
		t.Fatal(err)
	}
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "clean", "--all")
	if exitCode != 0 || stdout != "removed the build outputs and downloaded dependencies of every project on this machine from "+cacheDir+"\n" {
		t.Fatalf("clean --all failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "deps")); !os.IsNotExist(err) {
		t.Fatalf("expected deps dir deleted after clean --all, err=%v", err)
	}

	exitCode, stdout, _ = execCLI(t, cacheDir, "", "version")
	if exitCode != 0 || !strings.Contains(stdout, "moka "+mokaVersion) {
		t.Fatalf("unexpected version output: code=%d out=%q", exitCode, stdout)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "help")
	if exitCode != 0 || stderr != "" || !strings.Contains(stdout, "moka new hello && moka run hello") {
		t.Fatalf("unexpected help output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	exitCode, _, stderr = execCLI(t, cacheDir, "", "nope")
	if exitCode != 2 || !strings.Contains(stderr, "unknown command") {
		t.Fatalf("expected exit 2 on unknown command, code=%d err=%q", exitCode, stderr)
	}
}

func TestManifestJavacRelease(t *testing.T) {
	for _, tt := range []struct {
		manifest *Manifest
		want     string
	}{
		{nil, ""},
		{&Manifest{Java: 25}, ""},
		{&Manifest{Java: 21}, "21"},
		{&Manifest{Java: 25, Processors: map[string]string{"proc": "./proc.jar"}}, "25"},
	} {
		if got := tt.manifest.javacRelease(); got != tt.want {
			t.Errorf("%+v: --release %q, want %q", tt.manifest, got, tt.want)
		}
	}
}

func TestCLIProjectReleaseAndSourceDependency(t *testing.T) {
	cache := t.TempDir()
	t.Chdir(t.TempDir())
	writeJavaFile(t, "lib", "moka.toml", "name = \"lib\"\njava = 17\n")
	writeJavaFile(t, "lib", "src/main/Lib.java", `public class Lib {
    public static String first() { return java.util.List.of("ok").getFirst(); }
}`)
	writeJavaFile(t, "app", "moka.toml", "name = \"app\"\njava = 25\n[dependencies]\nlib = \"../lib\"\n")
	writeJavaFile(t, "app", "src/main/Main.java", `public class Main {
    public static void main(String[] args) { System.out.println(Lib.first()); }
}`)
	if code, _, stderr := execCLI(t, cache, "", "build", "-o", "classes", "app"); code != 0 {
		t.Fatal(stderr)
	}
	data, err := os.ReadFile("classes/Main.class")
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseClassFile(data)
	if err != nil || info.MajorVersion != 69 {
		t.Fatalf("expected Java 25 bytecode, got %+v, %v", info, err)
	}
	// A stricter target must also apply to dependencies and avoid the Java 25 cache.
	if code, _, stderr := execCLI(t, cache, "", "build", "--release", "17", "app"); code == 0 || !strings.Contains(stderr, "getFirst") {
		t.Fatalf("expected Java 17 API check to reject List.getFirst: %s", stderr)
	}
}

func TestCLIBuildDefaultOutputReleaseAndUTF8(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	source := `public class Utf8App {
    public static void main(String[] args) {
        System.out.println("hola España");
    }
}
`
	file := writeJavaFile(t, workDir, "src/Utf8App.java", source)

	// Run default moka build from workDir -> writes ./Utf8App.jar.
	originalWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWorkDir) }()

	exitCode, _, stderr := execCLI(t, cacheDir, "", "build", "--release", "17", file)
	if exitCode != 0 {
		t.Fatalf("default build failed: code=%d err=%s", exitCode, stderr)
	}
	defaultJar := filepath.Join(workDir, "Utf8App.jar")
	if _, err := os.Stat(defaultJar); err != nil {
		t.Fatalf("expected default Utf8App.jar: %v", err)
	}

	// Verify emitted bytecode major version is 61 (Java 17).
	classesDir := filepath.Join(workDir, "classes17")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "--release", "17", "-o", classesDir, file)
	if exitCode != 0 {
		t.Fatalf("build classes17 failed: %s", stderr)
	}
	classBytes, err := os.ReadFile(filepath.Join(classesDir, "Utf8App.class"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseClassFile(classBytes)
	if err != nil {
		t.Fatal(err)
	}
	if info.MajorVersion != 61 {
		t.Fatalf("expected Java 17 major version 61, got %d", info.MajorVersion)
	}

	// Verify UTF-8 output via moka run.
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", "--release", "17", file)
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola España" {
		t.Fatalf("unexpected UTF-8 output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLIMultiFileDirectoryBuildAndRun(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "myservice")
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	writeJavaFile(t, projectDir, "src/main/java/com/acme/model/Greeting.java", `package com.acme.model;
public record Greeting(String who) {}
`)
	writeJavaFile(t, projectDir, "src/main/java/com/acme/service/Greeter.java", `package com.acme.service;
import com.acme.model.Greeting;
public class Greeter {
    public String format(Greeting g) { return "hello " + g.who(); }
}
`)
	writeJavaFile(t, projectDir, "src/main/java/com/acme/Main.java", `package com.acme;
import com.acme.model.Greeting;
import com.acme.service.Greeter;
public class Main {
    public static void main(String[] args) {
        String who = args.length > 0 ? args[0] : "world";
        System.out.println(new Greeter().format(new Greeting(who)));
    }
}
`)
	// A stray .java inside build/ must be ignored by source discovery.
	writeJavaFile(t, projectDir, "build/Ignored.java", "this is not valid java")

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", "--timing", projectDir, "xavi")
	if exitCode != 0 || strings.TrimSpace(stdout) != "hello xavi" {
		t.Fatalf("multi-file run failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "3 files") {
		t.Fatalf("expected 3 files in timing, got %q", stderr)
	}

	// Second run must hit cache.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", projectDir, "again")
	if exitCode != 0 || strings.TrimSpace(stdout) != "hello again" || !strings.Contains(stderr, "cached") {
		t.Fatalf("expected cached multi-file run, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Edit one nested file -> cache must invalidate and pick up new behavior.
	writeJavaFile(t, projectDir, "src/main/java/com/acme/service/Greeter.java", `package com.acme.service;
import com.acme.model.Greeting;
public class Greeter {
    public String format(Greeting g) { return "hola " + g.who(); }
}
`)
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", projectDir, "xavi")
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola xavi" || strings.Contains(stderr, "cached") {
		t.Fatalf("expected recompile after nested edit, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Build runnable JAR from project directory.
	jarPath := filepath.Join(projectDir, "dist", "myservice.jar")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "-o", jarPath, projectDir)
	if exitCode != 0 {
		t.Fatalf("multi-file jar build failed: %s", stderr)
	}
	jarOutput, err := exec.Command(jdk.Java, "-jar", jarPath, "jar").CombinedOutput()
	if err != nil || strings.TrimSpace(string(jarOutput)) != "hola jar" {
		t.Fatalf("java -jar failed: err=%v out=%q", err, jarOutput)
	}

	// Bare `moka run` and `moka run -- --arg` from inside project directory default to ".".
	originalWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWorkDir) }()

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run")
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola world" {
		t.Fatalf("bare moka run failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", "--", "--flag")
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola --flag" {
		t.Fatalf("moka run -- --flag failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestNestedOutBuildTargetPackagesCompiled(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	writeJavaFile(t, projectDir, "moka.toml", "name = \"hex\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, projectDir, "src/main/app/adapters/out/Repo.java", `package app.adapters.out;
public class Repo { public static String name() { return "out"; } }
`)
	writeJavaFile(t, projectDir, "src/main/app/build/Builder.java", `package app.build;
public class Builder { public static String name() { return "build"; } }
`)
	writeJavaFile(t, projectDir, "src/main/app/target/Target.java", `package app.target;
public class Target { public static String name() { return "target"; } }
`)
	writeJavaFile(t, projectDir, "src/main/app/Main.java", `package app;
import app.adapters.out.Repo;
import app.build.Builder;
import app.target.Target;
public class Main {
    public static void main(String[] args) {
        System.out.println(Repo.name() + "-" + Builder.name() + "-" + Target.name());
    }
}
`)
	writeJavaFile(t, projectDir, "src/main/resources/ignored/Bad.java", "broken syntax {{{")
	writeJavaFile(t, projectDir, "src/test/app/adapters/out/RepoTest.java", `package app.adapters.out;
class RepoTest {
    void testOutPackageVisible() {
        assert Repo.name().equals("out");
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projectDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "out-build-target" {
		t.Fatalf("expected nested out/build/target packages to compile, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", projectDir)
	if exitCode != 0 || !strings.Contains(stdout, "PASS app.adapters.out.RepoTest#testOutPackageVisible") {
		t.Fatalf("expected test in adapters.out to run, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Flat root directory (no src/main) skips top-level build/out/target/test dirs,
	// while still compiling nested packages named out.
	flatDir := t.TempDir()
	writeJavaFile(t, flatDir, "out/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "build/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "src/test/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "com/demo/adapters/out/Nested.java", `package com.demo.adapters.out;
public class Nested { public static String ok() { return "nested-out-ok"; } }
`)
	writeJavaFile(t, flatDir, "Main.java", `import com.demo.adapters.out.Nested;
public class Main {
    public static void main(String[] args) {
        System.out.println(Nested.ok());
    }
}
`)

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", flatDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "nested-out-ok" {
		t.Fatalf("flat root nested out failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}
