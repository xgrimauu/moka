package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readZipEntries(t *testing.T, jarPath string) (map[string][]byte, []string) {
	t.Helper()
	reader, err := zip.OpenReader(jarPath)
	if err != nil {
		t.Fatalf("open zip %s: %v", jarPath, err)
	}
	defer reader.Close()

	entries := make(map[string][]byte, len(reader.File))
	order := make([]string, 0, len(reader.File))
	for _, zipFile := range reader.File {
		order = append(order, zipFile.Name)
		if zipFile.FileInfo().IsDir() || strings.HasSuffix(zipFile.Name, "/") {
			continue
		}
		rc, err := zipFile.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", zipFile.Name, err)
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			t.Fatalf("read zip entry %s: %v", zipFile.Name, readErr)
		}
		entries[zipFile.Name] = data
	}
	return entries, order
}

func runJavaJar(t *testing.T, jdk JDK, jarPath string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{"-jar", jarPath}, args...)
	cmd := exec.Command(jdk.Java, cmdArgs...)
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("java -jar %s failed: %v\noutput=%s", jarPath, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createBareGitDepRepo(t *testing.T, bareDir string, files map[string]string, tag string) string {
	t.Helper()
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runGit(bareDir, "init", "--bare", "-q"); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}

	seedDir := t.TempDir()
	initGitRepo(t, seedDir)
	for relPath, content := range files {
		writeJavaFile(t, seedDir, relPath, content)
	}
	commitAndTag(t, seedDir, "release "+tag, tag)

	if out, err := runGit(seedDir, "push", "-q", bareDir, "HEAD:refs/heads/main", "refs/tags/"+tag); err != nil {
		t.Fatalf("git push to bare repo: %v: %s", err, out)
	}
	commitSHA, err := runGit(seedDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v: %s", err, commitSHA)
	}
	return strings.TrimSpace(commitSHA)
}

func startFakeMavenServer(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(server.Close)
	t.Setenv("MOKA_MAVEN_REPO", server.URL)
	return server
}

func requireDaemonActive(t *testing.T, jdk JDK, cacheDir string) int {
	t.Helper()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("Unix sockets unavailable in test environment: %v", err)
	}
	status := getDaemonStatus(jdk, cacheDir)
	if !status.Running || status.PID <= 0 {
		t.Fatalf("expected warm MokaWorker daemon running with valid PID, got %+v", status)
	}
	return status.PID
}

func assertProcessExited(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected worker process pid=%d to exit, but it is still alive", pid)
}

func TestIntegrationInitBuildRunExecutableFatJar(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	projectDir := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	code, stdout, stderr := execCLI(t, cacheDir, "", "init", "--org", "com.example", "--name", "demo")
	if code != 0 || !strings.Contains(stdout, "initialized demo") {
		t.Fatalf("moka init failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	manifestRaw, err := os.ReadFile(filepath.Join(projectDir, "moka.toml"))
	if err != nil {
		t.Fatalf("read moka.toml: %v", err)
	}
	if !strings.Contains(string(manifestRaw), `org = "com.example"`) || !strings.Contains(string(manifestRaw), `name = "demo"`) {
		t.Fatalf("unexpected initialized moka.toml:\n%s", manifestRaw)
	}

	writeJavaFile(t, projectDir, "src/main/com/example/model/Payload.java", `package com.example.model;

public record Payload(String title, String body) {}
`)
	writeJavaFile(t, projectDir, "src/main/com/example/service/Renderer.java", `package com.example.service;

import com.example.model.Payload;

public final class Renderer {
    public static String render(Payload payload, String[] args) {
        return payload.title() + ":" + payload.body() + ":" + String.join(",", args);
    }
}
`)
	writeJavaFile(t, projectDir, "src/main/Main.java", `import com.example.model.Payload;
import com.example.service.Renderer;
import java.io.InputStream;
import java.util.Properties;

public class Main {
    public static void main(String[] args) throws Exception {
        Properties props = new Properties();
        try (InputStream in = Main.class.getResourceAsStream("/app.properties")) {
            if (in == null) {
                throw new IllegalStateException("missing /app.properties");
            }
            props.load(in);
        }
        Payload payload = new Payload(props.getProperty("app.title"), props.getProperty("app.env"));
        System.out.println(Renderer.render(payload, args));
    }
}
`)
	writeJavaFile(t, projectDir, "src/main/resources/app.properties", "app.title=demo-svc\napp.env=prod\n")

	// Warm run through MokaWorker daemon.
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", ".", "arg1", "arg2")
	if code != 0 || strings.TrimSpace(stdout) != "demo-svc:prod:arg1,arg2" {
		t.Fatalf("moka run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker, 3 files)") {
		t.Fatalf("expected warm worker compile of 3 files, got stderr=%q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	// Build executable fat JAR.
	jar1Path := filepath.Join(projectDir, "app.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", "app.jar")
	if code != 0 {
		t.Fatalf("moka build -o app.jar failed: code=%d err=%q", code, stderr)
	}

	jarOut := runJavaJar(t, jdk, jar1Path, "arg1", "arg2")
	if jarOut != "demo-svc:prod:arg1,arg2" {
		t.Fatalf("unexpected java -jar stdout: %q", jarOut)
	}

	// Second build (forcing full recompile via --no-cache) must produce valid JAR with identical entry list and bytes.
	jar2Path := filepath.Join(projectDir, "app2.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "--no-cache", "-o", "app2.jar")
	if code != 0 {
		t.Fatalf("second moka build failed: code=%d err=%q", code, stderr)
	}

	entries1, order1 := readZipEntries(t, jar1Path)
	_, order2 := readZipEntries(t, jar2Path)
	if !slices.Equal(order1, order2) {
		t.Fatalf("non-deterministic JAR entry list:\nfirst:  %v\nsecond: %v", order1, order2)
	}
	bytes1, err := os.ReadFile(jar1Path)
	if err != nil {
		t.Fatal(err)
	}
	bytes2, err := os.ReadFile(jar2Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes1, bytes2) {
		t.Fatal("expected deterministic fat JAR bytes across builds")
	}
	if string(entries1["app.properties"]) != "app.title=demo-svc\napp.env=prod\n" {
		t.Fatalf("missing or corrupted app.properties in JAR: %q", entries1["app.properties"])
	}
	if !strings.Contains(string(entries1["META-INF/MANIFEST.MF"]), "Main-Class: Main") {
		t.Fatalf("expected Main-Class: Main in MANIFEST.MF:\n%s", entries1["META-INF/MANIFEST.MF"])
	}
}

func TestIntegrationLocalAndGitSourceDepsWithLockfile(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	root := t.TempDir()

	// 1. Bare Git repo library tagged v1.0.0 using java.lang.reflect.
	bareRepoDir := filepath.Join(root, "gitreflect.git")
	expectedCommit := createBareGitDepRepo(t, bareRepoDir, map[string]string{
		"moka.toml": "name = \"gitreflect\"\njava = 21\n",
		"src/main/gitreflect/Reflector.java": `package gitreflect;

import java.lang.reflect.Method;

public final class Reflector {
    public static String upper(String input) throws Exception {
        Method m = String.class.getMethod("toUpperCase");
        return (String) m.invoke(input);
    }
}
`,
	}, "v1.0.0")

	// 2. Local folder library without reflection.
	localLibDir := filepath.Join(root, "localfmt")
	writeJavaFile(t, localLibDir, "moka.toml", "name = \"localfmt\"\njava = 21\n")
	writeJavaFile(t, localLibDir, "src/main/localfmt/Bracket.java", `package localfmt;

public final class Bracket {
    public static String wrap(String s) {
        return "[" + s + "]";
    }
}
`)

	// 3. Consumer app with comments in moka.toml.
	appDir := filepath.Join(root, "consumer")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, appDir)

	writeJavaFile(t, appDir, "moka.toml", `# Top-level project comment
org = "com.example"
name = "consumer"
java = 21
main = "app.Main"

[dependencies]
# Keep this comment inside dependencies
`)
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;

import gitreflect.Reflector;
import localfmt.Bracket;

public class Main {
    public static void main(String[] args) throws Exception {
        System.out.println(Bracket.wrap(Reflector.upper("moka-deps")));
    }
}
`)

	gitSpec := "file://" + bareRepoDir + "@v1.0.0"

	code, stdout, stderr := execCLI(t, cacheDir, "", "add", "../localfmt")
	if code != 0 || !strings.Contains(stdout, "added localfmt") {
		t.Fatalf("moka add ../localfmt failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "add", gitSpec)
	if code != 0 || !strings.Contains(stdout, "added gitreflect") {
		t.Fatalf("moka add git repo failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// Verify moka.toml comments preserved and entries written.
	tomlBytes, err := os.ReadFile(filepath.Join(appDir, "moka.toml"))
	if err != nil {
		t.Fatal(err)
	}
	tomlText := string(tomlBytes)
	for _, want := range []string{
		"# Top-level project comment",
		"# Keep this comment inside dependencies",
		`localfmt = "../localfmt"`,
		fmt.Sprintf(`gitreflect = %q`, gitSpec),
	} {
		if !strings.Contains(tomlText, want) {
			t.Fatalf("moka.toml missing %q:\n%s", want, tomlText)
		}
	}

	// Verify moka.lock pins exact commit & SHA-256.
	lockfile, ok, err := loadLockfile(appDir)
	if err != nil || !ok {
		t.Fatalf("loadLockfile failed: ok=%v err=%v", ok, err)
	}
	if len(lockfile.Git) != 1 {
		t.Fatalf("expected 1 git lock entry, got %+v", lockfile.Git)
	}
	gitLock := lockfile.Git[0]
	if gitLock.Commit != expectedCommit || gitLock.Ref != "v1.0.0" || len(gitLock.SHA256) != 64 {
		t.Fatalf("unexpected git lock entry: %+v (want commit %s)", gitLock, expectedCommit)
	}

	// Verify moka deps --json reports kinds and reflection flags accurately.
	code, depsJSON, stderr := execCLI(t, cacheDir, "", "deps", "--json")
	if code != 0 {
		t.Fatalf("moka deps --json failed: code=%d err=%q", code, stderr)
	}
	var depItems []struct {
		Kind           string `json:"kind"`
		Name           string `json:"name"`
		Spec           string `json:"spec"`
		UsesReflection bool   `json:"uses_reflection"`
	}
	if err := json.Unmarshal([]byte(depsJSON), &depItems); err != nil {
		t.Fatalf("unmarshal moka deps --json: %v\n%s", err, depsJSON)
	}
	if len(depItems) != 2 {
		t.Fatalf("expected 2 dependencies in JSON, got %+v", depItems)
	}
	byName := make(map[string]struct {
		Kind           string
		UsesReflection bool
	}, len(depItems))
	for _, item := range depItems {
		byName[item.Name] = struct {
			Kind           string
			UsesReflection bool
		}{Kind: item.Kind, UsesReflection: item.UsesReflection}
	}
	if got := byName["localfmt"]; got.Kind != "local-dir" || got.UsesReflection {
		t.Fatalf("unexpected localfmt dep metadata: %+v", got)
	}
	if got := byName["gitreflect"]; got.Kind != "git" || !got.UsesReflection {
		t.Fatalf("unexpected gitreflect dep metadata: %+v", got)
	}

	// moka sync succeeds.
	code, syncOut, stderr := execCLI(t, cacheDir, "", "sync")
	if code != 0 || !strings.Contains(syncOut, "synced 2 dependencies (1 using java.lang.reflect)") {
		t.Fatalf("moka sync failed: code=%d out=%q err=%q", code, syncOut, stderr)
	}

	// Reload lockfile and verify uses_reflection = true is persisted on [[git]].
	lockRaw, err := os.ReadFile(filepath.Join(appDir, "moka.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lockRaw), "uses_reflection = true") {
		t.Fatalf("expected uses_reflection = true in moka.lock:\n%s", lockRaw)
	}

	// moka run --timing executes cleanly with warm MokaWorker.
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing")
	if code != 0 || strings.TrimSpace(stdout) != "[MOKA-DEPS]" {
		t.Fatalf("moka run --timing failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "deps ") || !strings.Contains(stderr, "(2)") {
		t.Fatalf("expected timing line with 2 deps, got %q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	// moka build bundles both libraries into a working fat JAR.
	jarPath := filepath.Join(appDir, "consumer.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", jarPath)
	if code != 0 {
		t.Fatalf("moka build failed: code=%d err=%q", code, stderr)
	}
	if got := runJavaJar(t, jdk, jarPath); got != "[MOKA-DEPS]" {
		t.Fatalf("unexpected fat JAR output: %q", got)
	}
}

func TestIntegrationMavenTransitiveBOMAndResourceMerging(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	spiJar := buildTestJar(t, jdk, map[string]string{
		"demo/Spi.java": `package demo;
public interface Spi {
    String id();
}
`,
	}, nil)
	spiJarPath := filepath.Join(t.TempDir(), "spi-api.jar")
	if err := os.WriteFile(spiJarPath, spiJar, 0o644); err != nil {
		t.Fatal(err)
	}

	implAJar := buildTestJar(t, jdk,
		map[string]string{
			"demo/a/ImplA.java": `package demo.a;
import demo.Spi;
public class ImplA implements Spi {
    public String id() { return "impl-a"; }
}
`,
		},
		map[string]string{
			"META-INF/services/demo.Spi": "demo.a.ImplA\n",
			"META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports": "demo.a.ConfigA\n",
			"META-INF/SIGA.SF":  "Signature-Version: 1.0\n",
			"META-INF/SIGA.RSA": "signature-a",
		},
		spiJarPath,
	)

	implBJar := buildTestJar(t, jdk,
		map[string]string{
			"demo/b/ImplB.java": `package demo.b;
import demo.Spi;
public class ImplB implements Spi {
    public String id() { return "impl-b"; }
}
`,
		},
		map[string]string{
			"META-INF/services/demo.Spi": "demo.b.ImplB\n",
			"META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports": "demo.b.ConfigB\ndemo.a.ConfigA\n",
			"META-INF/SIGB.SF":  "Signature-Version: 1.0\n",
			"META-INF/SIGB.RSA": "signature-b",
		},
		spiJarPath,
	)

	parentPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.example</groupId>
  <artifactId>demo-parent</artifactId>
  <version>1.0.0</version>
  <packaging>pom</packaging>
  <properties>
    <spi.version>1.0.0</spi.version>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>com.example</groupId>
        <artifactId>spi-api</artifactId>
        <version>${spi.version}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>`

	bomPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.example</groupId>
  <artifactId>demo-bom</artifactId>
  <version>1.0.0</version>
  <packaging>pom</packaging>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>com.example</groupId>
        <artifactId>impl-a</artifactId>
        <version>1.1.0</version>
      </dependency>
      <dependency>
        <groupId>com.example</groupId>
        <artifactId>impl-b</artifactId>
        <version>2.2.0</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>`

	starterPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.example</groupId>
    <artifactId>demo-parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>demo-starter</artifactId>
  <version>1.0.0</version>
  <packaging>pom</packaging>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>com.example</groupId>
        <artifactId>demo-bom</artifactId>
        <version>1.0.0</version>
        <type>pom</type>
        <scope>import</scope>
      </dependency>
    </dependencies>
  </dependencyManagement>
  <dependencies>
    <dependency>
      <groupId>com.example</groupId>
      <artifactId>impl-a</artifactId>
    </dependency>
    <dependency>
      <groupId>com.example</groupId>
      <artifactId>impl-b</artifactId>
    </dependency>
  </dependencies>
</project>`

	implAPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.example</groupId>
    <artifactId>demo-parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>impl-a</artifactId>
  <version>1.1.0</version>
  <dependencies>
    <dependency>
      <groupId>com.example</groupId>
      <artifactId>spi-api</artifactId>
    </dependency>
  </dependencies>
</project>`

	implBPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <parent>
    <groupId>com.example</groupId>
    <artifactId>demo-parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>impl-b</artifactId>
  <version>2.2.0</version>
  <dependencies>
    <dependency>
      <groupId>com.example</groupId>
      <artifactId>spi-api</artifactId>
    </dependency>
  </dependencies>
</project>`

	spiPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.example</groupId>
  <artifactId>spi-api</artifactId>
  <version>1.0.0</version>
</project>`

	startFakeMavenServer(t, map[string][]byte{
		"/com/example/demo-parent/1.0.0/demo-parent-1.0.0.pom":   []byte(parentPOM),
		"/com/example/demo-bom/1.0.0/demo-bom-1.0.0.pom":         []byte(bomPOM),
		"/com/example/demo-starter/1.0.0/demo-starter-1.0.0.pom": []byte(starterPOM),
		"/com/example/impl-a/1.1.0/impl-a-1.1.0.pom":             []byte(implAPOM),
		"/com/example/impl-a/1.1.0/impl-a-1.1.0.jar":             implAJar,
		"/com/example/impl-b/2.2.0/impl-b-2.2.0.pom":             []byte(implBPOM),
		"/com/example/impl-b/2.2.0/impl-b-2.2.0.jar":             implBJar,
		"/com/example/spi-api/1.0.0/spi-api-1.0.0.pom":           []byte(spiPOM),
		"/com/example/spi-api/1.0.0/spi-api-1.0.0.jar":           spiJar,
	})

	appDir := filepath.Join(t.TempDir(), "spidemo")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, appDir)

	if code, _, stderr := execCLI(t, cacheDir, "", "init", "--org", "com.example", "--name", "spidemo"); code != 0 {
		t.Fatalf("moka init failed: %s", stderr)
	}
	code, out, stderr := execCLI(t, cacheDir, "", "add", "com.example:demo-starter:1.0.0")
	if code != 0 || !strings.Contains(out, "3 resolved dependencies") {
		t.Fatalf("moka add starter failed: code=%d out=%q err=%q", code, out, stderr)
	}

	writeJavaFile(t, appDir, "src/main/Main.java", `import demo.Spi;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.ServiceLoader;

public class Main {
    public static void main(String[] args) {
        List<String> ids = new ArrayList<>();
        for (Spi spi : ServiceLoader.load(Spi.class)) {
            ids.add(spi.id());
        }
        Collections.sort(ids);
        System.out.println(String.join(",", ids));
    }
}
`)

	fatJar := filepath.Join(appDir, "spidemo.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "--timing", "-o", fatJar)
	if code != 0 {
		t.Fatalf("moka build failed: code=%d err=%q", code, stderr)
	}
	if !strings.Contains(stderr, "(worker") {
		t.Fatalf("expected warm worker compile, got stderr=%q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	entries, _ := readZipEntries(t, fatJar)
	for name := range entries {
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "META-INF/") && (strings.HasSuffix(upper, ".SF") || strings.HasSuffix(upper, ".RSA")) {
			t.Fatalf("signature file should be stripped from fat JAR: %s", name)
		}
	}

	spiFile := string(entries["META-INF/services/demo.Spi"])
	if !strings.Contains(spiFile, "demo.a.ImplA") || !strings.Contains(spiFile, "demo.b.ImplB") {
		t.Fatalf("expected both ServiceLoader entries in META-INF/services/demo.Spi, got:\n%s", spiFile)
	}

	importsFile := string(entries["META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports"])
	if strings.Count(importsFile, "demo.a.ConfigA") != 1 || strings.Count(importsFile, "demo.b.ConfigB") != 1 {
		t.Fatalf("expected deduplicated Spring AutoConfiguration.imports entries, got:\n%s", importsFile)
	}

	if got := runJavaJar(t, jdk, fatJar); got != "impl-a,impl-b" {
		t.Fatalf("expected ServiceLoader.load(Spi.class) to load both impls, got %q", got)
	}
}

func TestIntegrationAnnotationProcessorIsolation(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	// Build a JSR-269 processor JAR that inspects @app.GenValue via AnnotationMirror
	// and generates app.GeneratedValue without requiring compile-time coupling to app.GenValue.
	processorJarBytes := buildTestJar(t, jdk,
		map[string]string{
			"com/apt/ValueProcessor.java": `package com.apt;

import java.io.IOException;
import java.io.UncheckedIOException;
import java.io.Writer;
import java.util.Map;
import java.util.Set;
import javax.annotation.processing.AbstractProcessor;
import javax.annotation.processing.RoundEnvironment;
import javax.annotation.processing.SupportedAnnotationTypes;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.AnnotationMirror;
import javax.lang.model.element.AnnotationValue;
import javax.lang.model.element.Element;
import javax.lang.model.element.ExecutableElement;
import javax.lang.model.element.TypeElement;
import javax.tools.JavaFileObject;

@SupportedAnnotationTypes("app.GenValue")
public final class ValueProcessor extends AbstractProcessor {
    @Override
    public SourceVersion getSupportedSourceVersion() {
        return SourceVersion.latestSupported();
    }

    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        for (TypeElement annType : annotations) {
            for (Element el : roundEnv.getElementsAnnotatedWith(annType)) {
                String val = "";
                for (AnnotationMirror mirror : el.getAnnotationMirrors()) {
                    if (mirror.getAnnotationType().toString().equals("app.GenValue")) {
                        for (Map.Entry<? extends ExecutableElement, ? extends AnnotationValue> entry : mirror.getElementValues().entrySet()) {
                            if (entry.getKey().getSimpleName().toString().equals("value")) {
                                val = String.valueOf(entry.getValue().getValue());
                            }
                        }
                    }
                }
                try {
                    JavaFileObject file = processingEnv.getFiler().createSourceFile("app.GeneratedValue");
                    try (Writer w = file.openWriter()) {
                        w.write("package app;\npublic final class GeneratedValue {\n    public static String get() { return \"" + val + "\"; }\n}\n");
                    }
                } catch (IOException e) {
                    throw new UncheckedIOException(e);
                }
            }
        }
        return true;
    }
}
`,
		},
		map[string]string{
			"META-INF/services/javax.annotation.processing.Processor": "com.apt.ValueProcessor\n",
		},
	)

	appDir := filepath.Join(t.TempDir(), "aptproj")
	if err := os.MkdirAll(filepath.Join(appDir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	procJarPath := filepath.Join(appDir, "tools", "value-proc.jar")
	if err := os.WriteFile(procJarPath, processorJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	chdirTemp(t, appDir)
	if code, _, stderr := execCLI(t, cacheDir, "", "init", "--org", "com.example", "--name", "aptproj"); code != 0 {
		t.Fatalf("moka init failed: %s", stderr)
	}

	// Verify Lombok is explicitly rejected.
	code, _, stderr := execCLI(t, cacheDir, "", "add", "--processor", "org.projectlombok:lombok:1.18.36")
	if code == 0 || !strings.Contains(stderr, "unsupported in moka") {
		t.Fatalf("expected Lombok rejection, code=%d err=%q", code, stderr)
	}
	manifestAfterReject, err := os.ReadFile(filepath.Join(appDir, "moka.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifestAfterReject), "lombok") {
		t.Fatalf("rejected Lombok must not be written to moka.toml:\n%s", manifestAfterReject)
	}

	// Add JSR-269 processor JAR.
	code, stdout, stderr := execCLI(t, cacheDir, "", "add", "--processor", "./tools/value-proc.jar")
	if code != 0 || !strings.Contains(stdout, "added processor value-proc") {
		t.Fatalf("moka add --processor failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	writeJavaFile(t, appDir, "src/main/app/GenValue.java", `package app;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target(ElementType.TYPE)
public @interface GenValue {
    String value();
}
`)
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;

@GenValue("generated-by-jsr269")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedValue.get());
    }
}
`)
	writeJavaFile(t, appDir, "src/test/app/GeneratedValueTest.java", `package app;

class GeneratedValueTest {
    void testGeneratedClassVisibleInTests() {
        assert GeneratedValue.get().equals("generated-by-jsr269");
    }
}
`)

	// Remove starter Main.java created by moka init and point moka.toml main to app.Main while preserving [processors].
	_ = os.Remove(filepath.Join(appDir, "src", "main", "Main.java"))
	manifestBytes, err := os.ReadFile(filepath.Join(appDir, "moka.toml"))
	if err != nil {
		t.Fatal(err)
	}
	updatedManifest := strings.Replace(string(manifestBytes), `main = "Main"`, `main = "app.Main"`, 1)
	if updatedManifest == string(manifestBytes) {
		t.Fatalf("expected main = \"Main\" in moka.toml:\n%s", manifestBytes)
	}
	if err := os.WriteFile(filepath.Join(appDir, "moka.toml"), []byte(updatedManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// moka run invokes generated class.
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing")
	if code != 0 || strings.TrimSpace(stdout) != "generated-by-jsr269" {
		t.Fatalf("moka run with processor failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	// moka test compiles against generated class and passes.
	code, stdout, stderr = execCLI(t, cacheDir, "", "test")
	if code != 0 || !strings.Contains(stdout, "PASS app.GeneratedValueTest#testGeneratedClassVisibleInTests") {
		t.Fatalf("moka test with processor failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	// moka build produces executable fat JAR without processor JAR classes.
	fatJar := filepath.Join(appDir, "aptproj.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", fatJar)
	if code != 0 {
		t.Fatalf("moka build failed: code=%d err=%q", code, stderr)
	}
	if got := runJavaJar(t, jdk, fatJar); got != "generated-by-jsr269" {
		t.Fatalf("unexpected fat JAR output: %q", got)
	}

	entries, _ := readZipEntries(t, fatJar)
	if _, ok := entries["app/GeneratedValue.class"]; !ok {
		t.Fatal("expected generated app/GeneratedValue.class in fat JAR")
	}
	for name := range entries {
		if strings.HasPrefix(name, "com/apt/") || name == "META-INF/services/javax.annotation.processing.Processor" {
			t.Fatalf("processor entry leaked into production fat JAR: %s", name)
		}
	}

	// Verify processor classes are isolated from src/main compile classpath.
	writeJavaFile(t, appDir, "src/main/app/LeakAttempt.java", `package app;
import com.apt.ValueProcessor;
public class LeakAttempt { Class<?> c = ValueProcessor.class; }
`)
	code, _, stderr = execCLI(t, cacheDir, "", "build")
	if code == 0 {
		t.Fatal("expected compile failure when src/main imports processor class")
	}
}

func TestIntegrationIncrementalEditABICascadeAndCache(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "moka.toml", "org = \"com.inc\"\nname = \"incapp\"\njava = 21\nmain = \"com.inc.app.Main\"\n")

	writeJavaFile(t, projDir, "src/main/com/inc/core/Formatter.java", `package com.inc.core;

public class Formatter {
    public static String format(String s) {
        return "[" + s + "]";
    }
}
`)
	writeJavaFile(t, projDir, "src/main/com/inc/svc/Greeter.java", `package com.inc.svc;

public class Greeter {
    public static String greet(String who) {
        return "hi " + who;
    }
}
`)
	writeJavaFile(t, projDir, "src/main/com/inc/util/Alpha.java", `package com.inc.util;

public class Alpha {
    public static String tag() { return "A"; }
}
`)
	writeJavaFile(t, projDir, "src/main/com/inc/util/Beta.java", `package com.inc.util;

public class Beta {
    public static String tag() { return "B"; }
}
`)
	writeJavaFile(t, projDir, "src/main/com/inc/app/Main.java", `package com.inc.app;

import com.inc.core.Formatter;
import com.inc.svc.Greeter;
import com.inc.util.Alpha;
import com.inc.util.Beta;

public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("moka") + " " + Formatter.format("ok") + ":" + Alpha.tag() + ":" + Beta.tag());
    }
}
`)

	// Initial full compile through warm MokaWorker daemon.
	code, stdout, stderr := execCLI(t, cacheDir, "", "run", "--timing", projDir)
	if code != 0 || strings.TrimSpace(stdout) != "hi moka [ok]:A:B" {
		t.Fatalf("initial run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker, 5 files)") {
		t.Fatalf("expected warm worker compile of 5 files, got %q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	// (a) Cached no-edit build hits cache.
	jarPath := filepath.Join(projDir, "incapp.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "--timing", "-o", jarPath, projDir)
	if code != 0 {
		t.Fatalf("cached build failed: code=%d err=%q", code, stderr)
	}
	if !strings.Contains(stderr, "(cached, 5 files)") {
		t.Fatalf("expected cache hit for unchanged build, got %q", stderr)
	}
	entriesBeforeDelete, _ := readZipEntries(t, jarPath)
	if _, hasBeta := entriesBeforeDelete["com/inc/util/Beta.class"]; !hasBeta {
		t.Fatal("expected com/inc/util/Beta.class in initial JAR")
	}

	// (b) Method-body-only edit recompiles ONLY 1/5 files (worker-inc).
	writeJavaFile(t, projDir, "src/main/com/inc/core/Formatter.java", `package com.inc.core;

public class Formatter {
    private static String bracket(String v) { return "<" + v + ">"; }

    public static String format(String s) {
        return bracket(s.toUpperCase());
    }
}
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", projDir)
	if code != 0 || strings.TrimSpace(stdout) != "hi moka <OK>:A:B" {
		t.Fatalf("body-only edit run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker-inc, 1/5 files)") {
		t.Fatalf("expected worker-inc 1/5 files on body-only edit, got %q", stderr)
	}

	// (c) Public method signature change (String -> CharSequence) cascades recompilation to Main.java (2/5 files)
	// without editing Main.java, preventing NoSuchMethodError at runtime.
	writeJavaFile(t, projDir, "src/main/com/inc/core/Formatter.java", `package com.inc.core;

public class Formatter {
    public static CharSequence format(String s) {
        return "{" + s + "}";
    }
}
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", projDir)
	if code != 0 || strings.TrimSpace(stdout) != "hi moka {ok}:A:B" {
		t.Fatalf("ABI-cascade run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker-inc, 2/5 files)") {
		t.Fatalf("expected worker-inc 2/5 files cascade to Main.java, got %q", stderr)
	}

	// Breaking signature change must also cascade to caller Main.java and report compile error there.
	writeJavaFile(t, projDir, "src/main/com/inc/core/Formatter.java", `package com.inc.core;

public class Formatter {
    public static CharSequence format(String s, int repeat) {
        return s.repeat(repeat);
    }
}
`)
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", jarPath, projDir)
	if code == 0 || !strings.Contains(stderr, "Main.java") {
		t.Fatalf("expected compile error cascading to Main.java, code=%d err=%q", code, stderr)
	}

	// Fix Main.java caller -> incremental compile of 2/5 files succeeds.
	writeJavaFile(t, projDir, "src/main/com/inc/app/Main.java", `package com.inc.app;

import com.inc.core.Formatter;
import com.inc.svc.Greeter;
import com.inc.util.Alpha;
import com.inc.util.Beta;

public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("moka") + " " + Formatter.format("ok", 2) + ":" + Alpha.tag() + ":" + Beta.tag());
    }
}
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", projDir)
	if code != 0 || strings.TrimSpace(stdout) != "hi moka okok:A:B" {
		t.Fatalf("post-fix run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker-inc, 2/5 files)") {
		t.Fatalf("expected worker-inc 2/5 files after fixing caller, got %q", stderr)
	}

	// (d) Deleting Beta.java removes its stale .class cleanly.
	if err := os.Remove(filepath.Join(projDir, "src/main/com/inc/util/Beta.java")); err != nil {
		t.Fatal(err)
	}
	// While Main.java still references Beta, compile must fail instead of linking stale Beta.class.
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", jarPath, projDir)
	if code == 0 || !strings.Contains(stderr, "Main.java") {
		t.Fatalf("expected compile error referencing missing Beta symbol, code=%d err=%q", code, stderr)
	}

	// Update Main.java without Beta -> rebuilt fat JAR and fresh classes output must not contain Beta.class.
	writeJavaFile(t, projDir, "src/main/com/inc/app/Main.java", `package com.inc.app;

import com.inc.core.Formatter;
import com.inc.svc.Greeter;
import com.inc.util.Alpha;

public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("moka") + " " + Formatter.format("ok", 2) + ":" + Alpha.tag());
    }
}
`)
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", jarPath, projDir)
	if code != 0 {
		t.Fatalf("rebuild after file deletion failed: code=%d err=%q", code, stderr)
	}
	entriesAfterDelete, _ := readZipEntries(t, jarPath)
	if _, hasBeta := entriesAfterDelete["com/inc/util/Beta.class"]; hasBeta {
		t.Fatal("stale com/inc/util/Beta.class remained in rebuilt JAR after deleting Beta.java")
	}
	if got := runJavaJar(t, jdk, jarPath); got != "hi moka okok:A" {
		t.Fatalf("unexpected JAR output after deletion: %q", got)
	}

	cleanClassesDir := filepath.Join(projDir, "clean-classes")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", cleanClassesDir, projDir)
	if code != 0 {
		t.Fatalf("build classes dir after deletion failed: code=%d err=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(cleanClassesDir, "com/inc/util/Beta.class")); !os.IsNotExist(err) {
		t.Fatalf("expected stale Beta.class absent from classes dir, stat err=%v", err)
	}
}

func TestIntegrationLintStrictFileAndJson(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	projectDir := filepath.Join(t.TempDir(), "lintproj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	writeJavaFile(t, projectDir, "moka.toml", "org = \"com.example\"\nname = \"lintproj\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, projectDir, "src/main/app/Helper.java", `package app;

import java.util.List;
import java.util.Map;

public final class Helper {
    public static List rawList() {
        return List.of("x");
    }
}
`)
	writeJavaFile(t, projectDir, "src/main/app/Main.java", `package app;

import java.util.*;

public class Main {
    public static void main(String[] args) {
        List<String> items = (List<String>) Helper.rawList();
        System.out.println(items);
    }
}
`)

	// 1. Project-wide moka lint --json --timing uses warm MokaWorker and reports findings from both files.
	code, stdout, stderr := execCLI(t, cacheDir, "", "lint", "--json", "--timing")
	if code != 1 {
		t.Fatalf("expected exit 1 on unconfigured lint findings, code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker,") {
		t.Fatalf("expected warm MokaWorker lint run, got stderr=%q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	var allFindings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &allFindings); err != nil {
		t.Fatalf("decode moka lint --json: %v\n%s", err, stdout)
	}
	seenRules := make(map[string]bool)
	seenFiles := make(map[string]bool)
	for _, d := range allFindings {
		seenRules[d.Rule] = true
		seenFiles[d.File] = true
	}
	for _, wantRule := range []string{"rawtypes", "unused-import", "unchecked", "wildcard-import"} {
		if !seenRules[wantRule] {
			t.Fatalf("expected rule %q in JSON findings: %+v", wantRule, allFindings)
		}
	}
	if !seenFiles["src/main/app/Helper.java"] || !seenFiles["src/main/app/Main.java"] {
		t.Fatalf("expected findings in both Helper.java and Main.java, got files=%v", seenFiles)
	}

	// 2. Single-file moka lint --file <path> --json resolves project deps yet emits only Main.java findings.
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--file", "src/main/app/Main.java", "--json", "--timing")
	if code != 1 {
		t.Fatalf("expected exit 1 on --file lint, code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker,") {
		t.Fatalf("expected warm MokaWorker on --file lint, got stderr=%q", stderr)
	}
	var fileFindings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &fileFindings); err != nil {
		t.Fatalf("decode --file lint json: %v\n%s", err, stdout)
	}
	if len(fileFindings) != 2 {
		t.Fatalf("expected exactly 2 findings in Main.java (unchecked + wildcard-import), got %+v", fileFindings)
	}
	for _, d := range fileFindings {
		if d.File != "src/main/app/Main.java" {
			t.Fatalf("unexpected finding outside target file: %+v", d)
		}
	}

	// 3. Configure [lint]: off + warn rules; exit 0 normally, exit 1 with --strict.
	writeJavaFile(t, projectDir, "moka.toml", `org = "com.example"
name = "lintproj"
java = 21
main = "app.Main"

[lint]
unused-import = "off"
wildcard-import = "off"
rawtypes = "warn"
unchecked = "warn"
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--json", "--timing")
	if code != 0 {
		t.Fatalf("expected exit 0 with only warn rules, code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker,") {
		t.Fatalf("expected warm worker, got stderr=%q", stderr)
	}
	var warnFindings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &warnFindings); err != nil {
		t.Fatalf("decode warn lint json: %v\n%s", err, stdout)
	}
	if len(warnFindings) != 2 {
		t.Fatalf("expected 2 warn findings (rawtypes + unchecked), got %+v", warnFindings)
	}
	for _, d := range warnFindings {
		if d.Severity != "warning" {
			t.Fatalf("expected warning severity for %+v", d)
		}
		if d.Rule == "unused-import" || d.Rule == "wildcard-import" {
			t.Fatalf("expected off rule to be suppressed, got %+v", d)
		}
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--strict")
	if code != 1 || !strings.Contains(stdout, "[rawtypes]") || !strings.Contains(stdout, "[unchecked]") {
		t.Fatalf("expected --strict to block on warn findings, code=%d out=%q err=%q", code, stdout, stderr)
	}

	// 4. Configure "error" override -> blocks even without --strict and emits severity="error".
	writeJavaFile(t, projectDir, "moka.toml", `org = "com.example"
name = "lintproj"
java = 21
main = "app.Main"

[lint]
unused-import = "off"
wildcard-import = "off"
rawtypes = "error"
unchecked = "warn"
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--json")
	if code != 1 {
		t.Fatalf("expected exit 1 with error rule, code=%d out=%q err=%q", code, stdout, stderr)
	}
	var errFindings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &errFindings); err != nil {
		t.Fatalf("decode error lint json: %v\n%s", err, stdout)
	}
	foundErrorRawtypes := false
	for _, d := range errFindings {
		if d.Rule == "rawtypes" && d.Severity == "error" {
			foundErrorRawtypes = true
		}
	}
	if !foundErrorRawtypes {
		t.Fatalf("expected rawtypes with severity=error, got %+v", errFindings)
	}

	// 5. All rules set to "off" -> exit 0 and empty JSON array.
	writeJavaFile(t, projectDir, "moka.toml", `org = "com.example"
name = "lintproj"
java = 21
main = "app.Main"

[lint]
unused-import = "off"
wildcard-import = "off"
rawtypes = "off"
unchecked = "off"
`)
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--json")
	if code != 0 || strings.TrimSpace(stdout) != "[]" {
		t.Fatalf("expected clean [] with all rules off, code=%d out=%q err=%q", code, stdout, stderr)
	}
}

func TestIntegrationTestLifecycleStage1AndResources(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	testMavenJar := buildTestJar(t, jdk, map[string]string{
		"testmaven/Check.java": `package testmaven;
public final class Check {
    public static void eq(String expected, String actual) {
        if (!expected.equals(actual)) {
            throw new AssertionError("expected " + expected + ", got " + actual);
        }
    }
}
`,
	}, nil)
	startFakeMavenServer(t, map[string][]byte{
		"/com/example/test-check/1.0.0/test-check-1.0.0.pom": []byte(`<project><modelVersion>4.0.0</modelVersion><groupId>com.example</groupId><artifactId>test-check</artifactId><version>1.0.0</version></project>`),
		"/com/example/test-check/1.0.0/test-check-1.0.0.jar": testMavenJar,
	})

	root := t.TempDir()
	localTestDepDir := filepath.Join(root, "testkit")
	writeJavaFile(t, localTestDepDir, "moka.toml", "name = \"testkit\"\njava = 21\n")
	writeJavaFile(t, localTestDepDir, "src/main/testkit/Fixtures.java", `package testkit;
public final class Fixtures {
    public static String token() { return "fixture-ok"; }
}
`)

	appDir := filepath.Join(root, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, appDir)

	writeJavaFile(t, appDir, "moka.toml", "org = \"com.example\"\nname = \"app\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, appDir, "src/main/resources/app.properties", "env=main\n")
	writeJavaFile(t, appDir, "src/main/resources/shared.txt", "from-main\n")
	writeJavaFile(t, appDir, "src/test/resources/app.properties", "env=test\n")
	writeJavaFile(t, appDir, "src/test/resources/test-only.txt", "only-in-test\n")

	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;

public class Main {
    public static String readRes(String path) throws Exception {
        try (InputStream in = Main.class.getResourceAsStream(path)) {
            return in == null ? "missing" : new String(in.readAllBytes(), StandardCharsets.UTF_8).trim();
        }
    }

    public static void main(String[] args) throws Exception {
        System.out.println(readRes("/app.properties") + "|" + readRes("/shared.txt"));
    }
}
`)

	writeJavaFile(t, appDir, "src/test/app/LifecycleTest.java", `package app;

import testkit.Fixtures;
import testmaven.Check;

class LifecycleTest {
    void testResourceOverride() throws Exception {
        Check.eq("env=test", Main.readRes("/app.properties"));
        Check.eq("from-main", Main.readRes("/shared.txt"));
        Check.eq("only-in-test", Main.readRes("/test-only.txt"));
    }

    void testJvmPropAndTestDeps() {
        Check.eq("bar", System.getProperty("foo", ""));
        Check.eq("fixture-ok", Fixtures.token());
    }

    void testNoisyStdoutRedirectedInJson() {
        System.out.println("NOISY_TEST_STDOUT_MUST_GO_TO_STDERR");
        assert true;
    }
}
`)

	if code, _, stderr := execCLI(t, cacheDir, "", "add", "--test", "../testkit"); code != 0 {
		t.Fatalf("moka add --test ../testkit failed: %s", stderr)
	}
	if code, _, stderr := execCLI(t, cacheDir, "", "add", "--test", "com.example:test-check:1.0.0"); code != 0 {
		t.Fatalf("moka add --test maven failed: %s", stderr)
	}

	// 1. Full test run with --jvm-arg=-Dfoo=bar and warm MokaWorker.
	code, stdout, stderr := execCLI(t, cacheDir, "", "test", "--timing", "--jvm-arg=-Dfoo=bar")
	if code != 0 || !strings.Contains(stdout, "3 passed, 0 failed") {
		t.Fatalf("moka test failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker") {
		t.Fatalf("expected warm worker compile during moka test, got stderr=%q", stderr)
	}
	requireDaemonActive(t, jdk, cacheDir)

	// 2. --filter substring matching.
	code, stdout, stderr = execCLI(t, cacheDir, "", "test", "--filter", "JvmProp", "--jvm-arg=-Dfoo=bar")
	if code != 0 || !strings.Contains(stdout, "PASS app.LifecycleTest#testJvmPropAndTestDeps") || !strings.Contains(stdout, "1 passed, 0 failed") {
		t.Fatalf("filtered test run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, "testResourceOverride") || strings.Contains(stdout, "testNoisyStdoutRedirectedInJson") {
		t.Fatalf("unmatched tests should not run with --filter:\n%s", stdout)
	}

	// 3. --filter with no match exits 1.
	code, _, stderr = execCLI(t, cacheDir, "", "test", "--filter", "NoSuchTestMethod")
	if code != 1 || !strings.Contains(stderr, "no tests matched filter") {
		t.Fatalf("expected exit 1 for unmatched filter, code=%d err=%q", code, stderr)
	}

	// 4. --json keeps stdout clean and redirects test System.out to stderr.
	code, jsonStdout, stderr := execCLI(t, cacheDir, "", "test", "--json", "--jvm-arg=-Dfoo=bar")
	if code != 0 {
		t.Fatalf("moka test --json failed: code=%d out=%q err=%q", code, jsonStdout, stderr)
	}
	if strings.Contains(jsonStdout, "NOISY_TEST_STDOUT_MUST_GO_TO_STDERR") {
		t.Fatalf("noisy test stdout leaked into JSON stdout:\n%s", jsonStdout)
	}
	if !strings.Contains(stderr, "NOISY_TEST_STDOUT_MUST_GO_TO_STDERR") {
		t.Fatalf("expected noisy test stdout redirected to stderr, got stderr=%q", stderr)
	}
	var report testJSONReport
	if err := json.Unmarshal([]byte(jsonStdout), &report); err != nil {
		t.Fatalf("invalid JSON from moka test --json: %v\nraw=%s", err, jsonStdout)
	}
	if report.Passed != 3 || report.Failed != 0 || len(report.Tests) != 3 {
		t.Fatalf("unexpected JSON test summary: %+v", report)
	}

	// 5. Production fat JAR excludes [test.dependencies], [test.maven], and src/test/resources.
	fatJar := filepath.Join(appDir, "prod.jar")
	code, _, stderr = execCLI(t, cacheDir, "", "build", "-o", fatJar)
	if code != 0 {
		t.Fatalf("moka build failed: code=%d err=%q", code, stderr)
	}
	entries, _ := readZipEntries(t, fatJar)
	for name := range entries {
		if strings.HasPrefix(name, "testkit/") || strings.HasPrefix(name, "testmaven/") || name == "test-only.txt" {
			t.Fatalf("test-only artifact leaked into production fat JAR: %s", name)
		}
	}
	if strings.TrimSpace(string(entries["app.properties"])) != "env=main" {
		t.Fatalf("expected main app.properties in fat JAR, got %q", entries["app.properties"])
	}
	if got := runJavaJar(t, jdk, fatJar); got != "env=main|from-main" {
		t.Fatalf("unexpected production fat JAR output: %q", got)
	}

	// 6. src/main cannot import [test.dependencies] or [test.maven].
	badKit := writeJavaFile(t, appDir, "src/main/app/BadKit.java", "package app; import testkit.Fixtures; public class BadKit { String s = Fixtures.token(); }\n")
	code, _, stderr = execCLI(t, cacheDir, "", "build")
	if code == 0 {
		t.Fatalf("expected compile error when src/main imports [test.dependencies], err=%q", stderr)
	}
	_ = os.Remove(badKit)

	writeJavaFile(t, appDir, "src/main/app/BadMaven.java", "package app; import testmaven.Check; public class BadMaven { void x() { Check.eq(\"a\", \"a\"); } }\n")
	code, _, stderr = execCLI(t, cacheDir, "", "build")
	if code == 0 {
		t.Fatalf("expected compile error when src/main imports [test.maven], err=%q", stderr)
	}
}

func TestIntegrationDaemonLifecycleAndClean(t *testing.T) {
	cacheDir := t.TempDir()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("Unix sockets unavailable in test environment: %v", err)
	}
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	workDir := t.TempDir()
	javaFile := writeJavaFile(t, workDir, "Hello.java", `public class Hello {
    public static void main(String[] args) {
        System.out.println("daemon-ok");
    }
}
`)

	pidRegexp := regexp.MustCompile(`pid=(\d+)`)
	parsePID := func(output string) int {
		matches := pidRegexp.FindStringSubmatch(output)
		if len(matches) != 2 {
			t.Fatalf("expected pid=<N> in output %q", output)
		}
		pid, convErr := strconv.Atoi(matches[1])
		if convErr != nil || pid <= 0 {
			t.Fatalf("invalid pid in output %q: %v", output, convErr)
		}
		return pid
	}

	// Initially stopped.
	code, stdout, stderr := execCLI(t, cacheDir, "", "daemon", "status")
	if code != 0 || !strings.HasPrefix(stdout, "stopped ") {
		t.Fatalf("expected initial stopped status, code=%d out=%q err=%q", code, stdout, stderr)
	}

	// Start daemon and verify running + valid PID.
	code, stdout, stderr = execCLI(t, cacheDir, "", "daemon", "start")
	if code != 0 || !strings.HasPrefix(stdout, "started ") {
		t.Fatalf("moka daemon start failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	pid1 := parsePID(stdout)
	if err := syscall.Kill(pid1, 0); err != nil {
		t.Fatalf("started daemon pid=%d is not alive: %v", pid1, err)
	}

	if pid := requireDaemonActive(t, jdk, cacheDir); pid != pid1 {
		t.Fatalf("expected daemon status pid=%d, got %d", pid1, pid)
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "daemon", "status")
	if code != 0 || !strings.HasPrefix(stdout, "running ") || parsePID(stdout) != pid1 {
		t.Fatalf("expected running status for pid=%d, code=%d out=%q err=%q", pid1, code, stdout, stderr)
	}

	// Warm moka run reuses the already-running daemon PID.
	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", javaFile)
	if code != 0 || strings.TrimSpace(stdout) != "daemon-ok" {
		t.Fatalf("warm moka run failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "(worker)") {
		t.Fatalf("expected warm worker compile, got stderr=%q", stderr)
	}
	code, stdout, _ = execCLI(t, cacheDir, "", "daemon", "status")
	if code != 0 || !strings.HasPrefix(stdout, "running ") || parsePID(stdout) != pid1 {
		t.Fatalf("expected daemon pid=%d to stay active after warm run, got %q", pid1, stdout)
	}

	// moka clean --all-projects removes the build subdirectories, keeps deps and stops the worker.
	if err := os.MkdirAll(filepath.Join(cacheDir, "deps"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "clean", "--all-projects")
	if code != 0 || stdout != "removed the build outputs of every project on this machine from "+cacheDir+"\nstopped the compiler worker\n" {
		t.Fatalf("moka clean --all-projects failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	assertProcessExited(t, pid1)
	for _, subdir := range []string{"builds", "incremental", "worker", "tmp"} {
		if _, err := os.Stat(filepath.Join(cacheDir, subdir)); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed after moka clean --all-projects, err=%v", subdir, err)
		}
	}
	if !isExistingDir(filepath.Join(cacheDir, "deps")) {
		t.Fatal("expected deps kept after moka clean --all-projects")
	}

	code, stdout, _ = execCLI(t, cacheDir, "", "daemon", "status")
	if code != 0 || !strings.HasPrefix(stdout, "stopped ") {
		t.Fatalf("expected stopped status after moka clean --all-projects, got %q", stdout)
	}

	// Start daemon again, perform warm run, then explicitly test `moka daemon stop`.
	code, stdout, stderr = execCLI(t, cacheDir, "", "daemon", "start")
	if code != 0 || !strings.HasPrefix(stdout, "started ") {
		t.Fatalf("second moka daemon start failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	pid2 := parsePID(stdout)
	if pid := requireDaemonActive(t, jdk, cacheDir); pid != pid2 {
		t.Fatalf("expected daemon status pid=%d, got %d", pid2, pid)
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "run", "--timing", javaFile)
	if code != 0 || strings.TrimSpace(stdout) != "daemon-ok" || !strings.Contains(stderr, "(worker)") {
		t.Fatalf("warm moka run #2 failed: code=%d out=%q err=%q", code, stdout, stderr)
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "daemon", "stop")
	if code != 0 || strings.TrimSpace(stdout) != "stopped" {
		t.Fatalf("moka daemon stop failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	assertProcessExited(t, pid2)

	code, stdout, _ = execCLI(t, cacheDir, "", "daemon", "status")
	if code != 0 || !strings.HasPrefix(stdout, "stopped ") {
		t.Fatalf("expected stopped status after moka daemon stop, got %q", stdout)
	}
}

func TestIntegrationCleanProject(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeJavaFile(t, root, "lib/moka.toml", "name = \"lib\"\n")
	writeJavaFile(t, root, "lib/src/main/lib/Words.java", "package lib;\npublic class Words { public static String hello() { return \"hello\"; } }\n")
	for _, name := range []string{"one", "two"} {
		manifest := "name = \"" + name + "\"\n"
		if name == "one" {
			manifest += "\n[dependencies]\nlib = \"../lib\"\n"
		}
		writeJavaFile(t, root, name+"/moka.toml", manifest)
		writeJavaFile(t, root, name+"/src/main/app/Main.java", "package app;\npublic class Main { public static void main(String[] args) { System.out.println(Greeter.greet()); } }\n")
		greeting := `"hello"`
		if name == "one" {
			greeting = "lib.Words.hello()"
		}
		writeJavaFile(t, root, name+"/src/main/app/Greeter.java", "package app;\npublic class Greeter { public static String greet() { return "+greeting+" + \" "+name+"\"; } }\n")
		writeJavaFile(t, root, name+"/src/main/app/Extra.java", "package app;\npublic class Extra {}\n")
		writeJavaFile(t, root, name+"/src/test/app/GreeterTest.java", "package app;\nclass GreeterTest { void testGreet() { assert Greeter.greet().equals(\"hello "+name+"\"); } }\n")
	}

	stagePattern := regexp.MustCompile(`(main|test) \S+ \(([^)]*)\)`)
	testStages := func(dir string, flags ...string) map[string]string {
		t.Helper()
		code, stdout, stderr := execCLI(t, cacheDir, "", append(append([]string{"test", "--timing"}, flags...), dir)...)
		if code != 0 || !strings.Contains(stdout, "1 passed") {
			t.Fatalf("moka test %s failed: code=%d out=%q err=%q", dir, code, stdout, stderr)
		}
		stages := map[string]string{}
		for _, match := range stagePattern.FindAllStringSubmatch(stderr, -1) {
			stages[match[1]] = match[2]
		}
		return stages
	}
	requireStages := func(dir, wantMain, wantTest string, flags ...string) {
		t.Helper()
		if stages := testStages(dir, flags...); stages["main"] != wantMain || stages["test"] != wantTest {
			t.Fatalf("moka test --timing %s: want main (%s) and test (%s), got %v", dir, wantMain, wantTest, stages)
		}
	}
	buildEntries := func() int {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(cacheDir, "builds"))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	oneDir, twoDir := filepath.Join(root, "one"), filepath.Join(root, "two")

	testStages(oneDir)
	testStages(twoDir)
	requireStages(oneDir, "cached, 3 files", "cached")
	requireStages(twoDir, "cached, 3 files", "cached")
	workerPID := requireDaemonActive(t, jdk, cacheDir)
	entriesBefore := buildEntries()

	t.Chdir(oneDir)
	code, stdout, stderr := execCLI(t, cacheDir, "", "clean")
	if code != 0 || stdout != "removed the main and test build outputs of "+oneDir+"\n" || stderr != "" {
		t.Fatalf("moka clean failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if entries := buildEntries(); entries != entriesBefore-2 {
		t.Fatalf("expected moka clean to remove 2 of %d build entries, %d left", entriesBefore, entries)
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "clean")
	if code != 0 || !strings.HasPrefix(stdout, "nothing to remove for the current sources of "+oneDir+";") || stderr != "" {
		t.Fatalf("second moka clean: code=%d out=%q err=%q", code, stdout, stderr)
	}
	requireStages(twoDir, "cached, 3 files", "cached")
	requireStages(".", "worker, 3 files", "worker")
	if pid := requireDaemonActive(t, jdk, cacheDir); pid != workerPID {
		t.Fatalf("expected moka clean to keep worker pid=%d, got %d", workerPID, pid)
	}

	t.Chdir(root)
	code, stdout, stderr = execCLI(t, cacheDir, "", "clean", "two")
	if code != 0 || stdout != "removed the main and test build outputs of "+twoDir+"\n" || stderr != "" {
		t.Fatalf("moka clean two failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	requireStages(oneDir, "cached, 3 files", "cached")
	requireStages(twoDir, "worker, 3 files", "worker")

	writeJavaFile(t, root, "two/src/main/app/Greeter.java", "package app;\npublic class Greeter { public static String greet() { return \"hel\" + \"lo two\"; } }\n")
	code, stdout, stderr = execCLI(t, cacheDir, "", "clean", "two")
	if code != 0 || stdout != "removed the main build outputs of "+twoDir+"\n" || stderr != "" {
		t.Fatalf("moka clean two after an edit failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	requireStages(twoDir, "worker, 3 files", "worker")
	if pid := requireDaemonActive(t, jdk, cacheDir); pid != workerPID {
		t.Fatalf("expected moka clean to keep worker pid=%d, got %d", workerPID, pid)
	}

	testStages(twoDir, "--enable-preview")
	requireStages(twoDir, "cached, 3 files", "cached", "--enable-preview")
	if code, stdout, stderr = execCLI(t, cacheDir, "", "clean", "two"); code != 0 || stdout != "removed the main and test build outputs of "+twoDir+"\n" {
		t.Fatalf("moka clean two after a preview build failed: code=%d out=%q err=%q", code, stdout, stderr)
	}
	requireStages(twoDir, "worker, 3 files", "worker", "--enable-preview")
}

func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		content := entry.Type().String()
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = string(data)
		}
		snapshot[path] = content
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return snapshot
}

func TestIntegrationCleanPreparesNothing(t *testing.T) {
	jdk, err := detectJDK()
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	t.Setenv("MOKA_MAVEN_REPO", "http://127.0.0.1:9/maven2")
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	writeProject := func(name, dependencies string) string {
		writeJavaFile(t, root, name+"/moka.toml", "name = \""+name+"\"\n\n"+dependencies)
		writeJavaFile(t, root, name+"/src/main/app/Main.java", "package app;\npublic class Main { public static void main(String[] args) { System.out.println(\"ok\"); } }\n")
		return filepath.Join(root, name)
	}
	requireUntouchedClean := func(cacheDir, projectDir string) {
		t.Helper()
		cacheBefore, projectBefore := snapshotTree(t, cacheDir), snapshotTree(t, projectDir)
		code, stdout, stderr := execCLI(t, cacheDir, "", "clean", projectDir)
		if code != 0 || !strings.HasPrefix(stdout, "nothing to remove for the current sources of "+projectDir+";") || stderr != "" {
			t.Fatalf("moka clean %s: code=%d out=%q err=%q", projectDir, code, stdout, stderr)
		}
		if cacheAfter := snapshotTree(t, cacheDir); !maps.Equal(cacheBefore, cacheAfter) {
			t.Fatalf("moka clean changed the cache: before=%v after=%v", slices.Sorted(maps.Keys(cacheBefore)), slices.Sorted(maps.Keys(cacheAfter)))
		}
		if projectAfter := snapshotTree(t, projectDir); !maps.Equal(projectBefore, projectAfter) {
			t.Fatalf("moka clean changed the project: before=%v after=%v", slices.Sorted(maps.Keys(projectBefore)), slices.Sorted(maps.Keys(projectAfter)))
		}
		if status := getDaemonStatus(jdk, cacheDir); status.Running {
			t.Fatalf("moka clean started the worker: %+v", status)
		}
	}

	requireUntouchedClean(t.TempDir(), writeProject("withmaven", "[maven]\ngson = \"com.google.code.gson:gson:2.10.1\"\n"))

	gitCacheDir := t.TempDir()
	bareRepoDir := filepath.Join(root, "gitlib.git")
	createBareGitDepRepo(t, bareRepoDir, map[string]string{
		"moka.toml":                   "name = \"gitlib\"\n",
		"src/main/gitlib/GitLib.java": "package gitlib;\npublic class GitLib {}\n",
	}, "v1.0.0")
	withGitDir := writeProject("withgit", "[dependencies]\ngitlib = \"file://"+bareRepoDir+"@v1.0.0\"\n")
	requireUntouchedClean(gitCacheDir, withGitDir)

	if code, _, stderr := execCLI(t, gitCacheDir, "", "build", "--no-daemon", "-o", filepath.Join(root, "withgit.jar"), withGitDir); code != 0 {
		t.Fatalf("moka build withgit failed: code=%d err=%q", code, stderr)
	}
	depsBefore, projectBefore := snapshotTree(t, filepath.Join(gitCacheDir, "deps")), snapshotTree(t, withGitDir)
	code, stdout, stderr := execCLI(t, gitCacheDir, "", "clean", withGitDir)
	if code != 0 || stdout != "removed the main build outputs of "+withGitDir+"\n" || stderr != "" {
		t.Fatalf("moka clean with a prepared git dependency: code=%d out=%q err=%q", code, stdout, stderr)
	}
	if !maps.Equal(depsBefore, snapshotTree(t, filepath.Join(gitCacheDir, "deps"))) || !maps.Equal(projectBefore, snapshotTree(t, withGitDir)) {
		t.Fatal("moka clean changed the downloaded dependencies or the project")
	}
	if err := os.RemoveAll(filepath.Join(gitCacheDir, "deps", "git")); err != nil {
		t.Fatal(err)
	}
	requireUntouchedClean(gitCacheDir, withGitDir)

	localCacheDir := t.TempDir()
	writeJavaFile(t, root, "locallib/moka.toml", "name = \"locallib\"\n")
	libSource := writeJavaFile(t, root, "locallib/src/main/locallib/Lib.java", "package locallib;\npublic class Lib {}\n")
	withLocalDir := writeProject("withlocal", "[dependencies]\nlocallib = \"../locallib\"\n")
	if code, _, stderr := execCLI(t, localCacheDir, "", "build", "-o", filepath.Join(root, "withlocal.jar"), withLocalDir); code != 0 {
		t.Fatalf("moka build withlocal failed: code=%d err=%q", code, stderr)
	}
	if code, _, stderr := execCLI(t, localCacheDir, "", "clean", "--all-projects"); code != 0 {
		t.Fatalf("moka clean --all-projects failed: code=%d err=%q", code, stderr)
	}
	requireUntouchedClean(localCacheDir, withLocalDir)
	if err := os.WriteFile(libSource, []byte("package locallib;\npublic class Lib { broken }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	requireUntouchedClean(localCacheDir, withLocalDir)
}

func TestIntegrationNativeAccess(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()

	writeJavaFile(t, root, "nativelib/moka.toml", "name = \"nativelib\"\njava = 25\nnative-access = true\n")
	writeJavaFile(t, root, "nativelib/src/main/nativelib/Native.java", `package nativelib;

public final class Native {
    public static String probe() {
        try {
            System.loadLibrary("moka-no-such-library");
            return "loaded";
        } catch (UnsatisfiedLinkError e) {
            return "not-loaded";
        }
    }
}
`)

	appDir := filepath.Join(root, "app")
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;

public final class Main {
    public static void main(String[] args) {
        System.out.println(nativelib.Native.probe());
    }
}
`)
	writeJavaFile(t, appDir, "src/test/app/MainTest.java", `package app;

class MainTest {
    void testProbe() {
        assert nativelib.Native.probe().equals("not-loaded");
    }
}
`)
	chdirTemp(t, appDir)

	const restrictedWarning = "WARNING: A restricted method"
	const nativeAccessAttr = "Enable-Native-Access: ALL-UNNAMED\r\n"
	appManifest := "name = \"app\"\njava = 25\nmain = \"app.Main\"\n\n[dependencies]\nnativelib = \"../nativelib\"\n"

	assertNativeAccess := func(enabled bool) {
		t.Helper()
		code, stdout, stderr := execCLI(t, cacheDir, "", "run")
		if code != 0 || strings.TrimSpace(stdout) != "not-loaded" || strings.Contains(stderr, restrictedWarning) == enabled {
			t.Fatalf("moka run with native access %v: code=%d out=%q err=%q", enabled, code, stdout, stderr)
		}
		code, stdout, stderr = execCLI(t, cacheDir, "", "test")
		if code != 0 || !strings.Contains(stdout, "1 passed") || strings.Contains(stderr, restrictedWarning) == enabled {
			t.Fatalf("moka test with native access %v: code=%d out=%q err=%q", enabled, code, stdout, stderr)
		}
		code, _, stderr = execCLI(t, cacheDir, "", "build", "--timing", "-o", "app.jar")
		if code != 0 {
			t.Fatalf("moka build: code=%d err=%q", code, stderr)
		}
		if !strings.Contains(stderr, "(cached") {
			t.Fatalf("expected a fully cached build, got %q", stderr)
		}
		entries, _ := readZipEntries(t, filepath.Join(appDir, "app.jar"))
		if strings.Contains(string(entries["META-INF/MANIFEST.MF"]), nativeAccessAttr) != enabled {
			t.Fatalf("MANIFEST.MF with native access %v:\n%s", enabled, entries["META-INF/MANIFEST.MF"])
		}
		code, stdout, stderr = execCLI(t, cacheDir, "", "run", "app.jar")
		if code != 0 || strings.TrimSpace(stdout) != "not-loaded" || strings.Contains(stderr, restrictedWarning) == enabled {
			t.Fatalf("moka run app.jar with native access %v: code=%d out=%q err=%q", enabled, code, stdout, stderr)
		}
	}

	writeJavaFile(t, appDir, "moka.toml", appManifest)
	assertNativeAccess(false)
	writeJavaFile(t, appDir, "moka.toml", "native-access = true\n"+appManifest)
	assertNativeAccess(true)
	writeJavaFile(t, appDir, "moka.toml", appManifest)
	assertNativeAccess(false)

	writeJavaFile(t, appDir, "moka.toml", "native-access = \"yes\"\n"+appManifest)
	code, _, stderr := execCLI(t, cacheDir, "", "run")
	if code != 1 || !strings.Contains(stderr, `native-access = "yes"`) || !strings.Contains(stderr, "of type bool") {
		t.Fatalf("expected native-access = \"yes\" to be rejected, got code=%d err=%q", code, stderr)
	}
}

func TestIntegrationLintChecksTestSources(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()
	writeJavaFile(t, root, "testkit/moka.toml", "name = \"testkit\"\njava = 21\n")
	writeJavaFile(t, root, "testkit/src/main/testkit/Fixtures.java", `package testkit;

public final class Fixtures {
    public static String token() { return "fixture-ok"; }
}
`)

	appDir := filepath.Join(root, "app")
	writeJavaFile(t, appDir, "moka.toml", `org = "com.example"
name = "app"
java = 21
main = "app.Main"

[test.dependencies]
testkit = "../testkit"

[lint]
unused-import = "error"
wildcard-import = "error"
rawtypes = "error"
`)
	cleanMain := `package app;

public class Main {
    public static String greet() { return "hello"; }
    public static void main(String[] args) { System.out.println(greet()); }
}
`
	mainFile := writeJavaFile(t, appDir, "src/main/app/Main.java", cleanMain)
	writeJavaFile(t, appDir, "src/test/app/MainTest.java", `package app;

import testkit.Fixtures;

class MainTest {
    void testGreet() { assert (Main.greet() + Fixtures.token()).equals("hellofixture-ok"); }
}
`)
	chdirTemp(t, appDir)

	code, stdout, stderr := execCLI(t, cacheDir, "", "lint", "--strict")
	if code != 0 || stdout != "" {
		t.Fatalf("expected clean lint for a test using [test.dependencies], code=%d out=%q err=%q", code, stdout, stderr)
	}

	writeJavaFile(t, appDir, "src/test/BrokenTest.java", `import java.util.*;
import java.io.File;

class BrokenTest {
    void testX() { int x = "a"; List raw = null; }
}
`)
	writeJavaFile(t, appDir, "src/main/app/Main.java", strings.Replace(cleanMain, "public static String greet", "static java.util.List raw;\n    public static String greet", 1))
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--strict")
	if code != 1 {
		t.Fatalf("expected exit 1 for broken test sources, code=%d out=%q err=%q", code, stdout, stderr)
	}
	wantLines := []string{
		"src/main/app/Main.java:4:21 error [rawtypes]",
		"src/test/BrokenTest.java:1:1 error [wildcard-import]",
		"src/test/BrokenTest.java:2:1 error [unused-import]",
		"src/test/BrokenTest.java:5:28 error [compile]",
		"src/test/BrokenTest.java:5:33 error [rawtypes]",
	}
	gotLines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("expected %d findings, got:\n%s", len(wantLines), stdout)
	}
	for i, want := range wantLines {
		if !strings.HasPrefix(gotLines[i], want) {
			t.Fatalf("finding %d: expected prefix %q, got:\n%s", i, want, stdout)
		}
	}
	if noDaemonCode, noDaemonOut, noDaemonErr := execCLI(t, cacheDir, "", "lint", "--strict", "--no-daemon"); noDaemonCode != 1 || noDaemonOut != stdout {
		t.Fatalf("expected --no-daemon to report the same findings, code=%d out=%q err=%q", noDaemonCode, noDaemonOut, noDaemonErr)
	}
	if err := os.WriteFile(mainFile, []byte(cleanMain), 0o644); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--strict", "--json")
	var findings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &findings); err != nil {
		t.Fatalf("decode lint json: %v\n%s", err, stdout)
	}
	if code != 1 || len(findings) != 4 {
		t.Fatalf("expected exit 1 and 4 JSON findings, code=%d out=%s err=%q", code, stdout, stderr)
	}
	for _, finding := range findings {
		if finding.File != "src/test/BrokenTest.java" {
			t.Fatalf("expected findings in src/test/BrokenTest.java only, got %+v", findings)
		}
	}

	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--file", "src/test/app/MainTest.java")
	if code != 0 || stdout != "" {
		t.Fatalf("expected clean --file lint on a clean test, code=%d out=%q err=%q", code, stdout, stderr)
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "src/test/BrokenTest.java")
	if code != 1 || strings.Count(stdout, "src/test/BrokenTest.java:") != 4 || strings.Count(stdout, "\n") != 4 {
		t.Fatalf("expected the 4 BrokenTest findings from a positional test file, code=%d out=%q err=%q", code, stdout, stderr)
	}

	writeJavaFile(t, appDir, "src/main/app/BadKit.java", "package app;\n\nimport testkit.Fixtures;\n\npublic class BadKit { String token = Fixtures.token(); }\n")
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if code != 1 || !strings.Contains(stdout, "src/main/app/BadKit.java:3") || !strings.Contains(stdout, "[compile]") || strings.Contains(stdout, "src/test/") {
		t.Fatalf("expected only the src/main error when src/main imports a test-only dependency, code=%d out=%q err=%q", code, stdout, stderr)
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--json", "--file", "src/test/app/MainTest.java")
	findings = nil
	if err := json.Unmarshal([]byte(stdout), &findings); err != nil {
		t.Fatalf("decode --file lint json while src/main does not compile: %v\nout=%q err=%q", err, stdout, stderr)
	}
	if code != 1 || len(findings) == 0 {
		t.Fatalf("expected the src/main compile errors for a test file, code=%d out=%s err=%q", code, stdout, stderr)
	}
	for _, finding := range findings {
		if finding.File != "src/main/app/BadKit.java" || finding.Rule != "compile" {
			t.Fatalf("expected only src/main/app/BadKit.java compile errors, got %+v", findings)
		}
	}

	for _, path := range []string{"src/main", "src/test/app"} {
		if err := os.RemoveAll(filepath.Join(appDir, path)); err != nil {
			t.Fatal(err)
		}
	}
	code, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if code != 1 || strings.Count(stdout, "src/test/BrokenTest.java:") != 4 || strings.Count(stdout, "\n") != 4 {
		t.Fatalf("expected the 4 BrokenTest findings in a project with only src/test, code=%d out=%q err=%q", code, stdout, stderr)
	}
}

func TestIntegrationTestThreads(t *testing.T) {
	cacheDir := t.TempDir()
	const manifest = "name = \"threads\"\njava = 25\n"
	const overlapTest = `package threads;

import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

class OverlapTest {
    private static final CountDownLatch BOTH_RUNNING = new CountDownLatch(2);

    void testFirst() throws InterruptedException {
        meetTheOther();
    }

    void testSecond() throws InterruptedException {
        meetTheOther();
    }

    private static void meetTheOther() throws InterruptedException {
        BOTH_RUNNING.countDown();
        assert BOTH_RUNNING.await(10, TimeUnit.SECONDS) : "the other test did not start while this one ran";
    }
}
`
	const aloneTest = `package threads;

import java.util.concurrent.atomic.AtomicInteger;

class AloneTest {
    private static final AtomicInteger RUNNING = new AtomicInteger();

    void testOne() throws InterruptedException {
        runAlone();
    }

    void testTwo() throws InterruptedException {
        runAlone();
    }

    void testThree() throws InterruptedException {
        runAlone();
    }

    private static void runAlone() throws InterruptedException {
        String thread = Thread.currentThread().getName();
        assert thread.equals("main") : "ran on thread " + thread;
        assert RUNNING.incrementAndGet() == 1 : "another test is running";
        Thread.sleep(50);
        RUNNING.decrementAndGet();
    }
}
`
	project := func(t *testing.T, manifest string, sources map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		writeJavaFile(t, dir, "moka.toml", manifest)
		for relPath, source := range sources {
			writeJavaFile(t, dir, relPath, source)
		}
		return dir
	}
	expectAllPass := func(t *testing.T, summary string, args ...string) {
		t.Helper()
		code, stdout, stderr := execCLI(t, cacheDir, "", append([]string{"test"}, args...)...)
		if code != 0 || !strings.Contains(stdout, summary) {
			t.Fatalf("moka test %v: expected %q, got code=%d out=%q err=%q", args, summary, code, stdout, stderr)
		}
	}
	hasTwoProcessors := runtime.NumCPU() >= 2

	t.Run("tests overlap", func(t *testing.T) {
		dir := project(t, manifest, map[string]string{"src/test/threads/OverlapTest.java": overlapTest})
		if hasTwoProcessors {
			expectAllPass(t, "2 passed, 0 failed", dir)
		}
		expectAllPass(t, "2 passed, 0 failed", dir, "--threads", "2")
	})

	t.Run("one thread is one thread", func(t *testing.T) {
		dir := project(t, manifest+"\n[test]\nthreads = 1\n", map[string]string{"src/test/threads/AloneTest.java": aloneTest})
		expectAllPass(t, "3 passed, 0 failed", dir)
		writeJavaFile(t, dir, "moka.toml", manifest)
		expectAllPass(t, "3 passed, 0 failed", dir, "--threads", "1")
		expectAllPass(t, "1 passed, 0 failed", dir, "--filter", "AloneTest#testOne")
	})

	t.Run("the flag beats moka.toml", func(t *testing.T) {
		overlapDir := project(t, manifest+"\n[test]\nthreads = 1\n", map[string]string{"src/test/threads/OverlapTest.java": overlapTest})
		expectAllPass(t, "2 passed, 0 failed", overlapDir, "--threads", "2")
		aloneDir := project(t, manifest+"\n[test]\nthreads = 2\n", map[string]string{"src/test/threads/AloneTest.java": aloneTest})
		expectAllPass(t, "3 passed, 0 failed", aloneDir, "--threads", "1")

		if hasTwoProcessors {
			libDir := project(t, "name = \"lib\"\njava = 25\n\n[test]\nthreads = 1\n", map[string]string{"src/main/lib/Lib.java": "package lib;\n\npublic final class Lib {}\n"})
			dependentDir := project(t, manifest+"\n[dependencies]\nlib = "+strconv.Quote(libDir)+"\n", map[string]string{"src/test/threads/OverlapTest.java": overlapTest})
			expectAllPass(t, "2 passed, 0 failed", dependentDir)
		}
	})

	t.Run("order and format", func(t *testing.T) {
		dir := project(t, manifest, map[string]string{"src/test/order/SequenceTest.java": `package order;

import java.io.IOException;

class SequenceTest {
    void testSlowFirst() throws InterruptedException {
        Thread.sleep(400);
    }

    void testQuick() {
    }

    void testBroken() {
        throw new IllegalStateException("broken on purpose", new IOException("root cause"));
    }

    void testAfterBroken() {
    }
}
`, "src/test/LastTest.java": `class LastTest {
    void testLast() {
    }
}
`})
		times := regexp.MustCompile(`\d+\.\d+ms`)
		runWith := func(threads string) (string, testJSONReport) {
			t.Helper()
			code, plain, stderr := execCLI(t, cacheDir, "", "test", dir, "--threads", threads)
			if code != 1 {
				t.Fatalf("--threads %s: expected exit 1, got code=%d out=%q err=%q", threads, code, plain, stderr)
			}
			code, rawJSON, stderr := execCLI(t, cacheDir, "", "test", dir, "--threads", threads, "--json")
			var report testJSONReport
			if err := json.Unmarshal([]byte(rawJSON), &report); err != nil || code != 1 {
				t.Fatalf("--threads %s --json: code=%d decode=%v out=%q err=%q", threads, code, err, rawJSON, stderr)
			}
			report.DurationMs = 0
			for i := range report.Tests {
				report.Tests[i].DurationMs = 0
			}
			return times.ReplaceAllString(plain, "Tms"), report
		}
		onePlain, oneJSON := runWith("1")
		fourPlain, fourJSON := runWith("4")
		expectedPlain := `PASS LastTest#testLast (Tms)
PASS order.SequenceTest#testSlowFirst (Tms)
PASS order.SequenceTest#testQuick (Tms)
FAIL order.SequenceTest#testBroken (Tms): java.lang.IllegalStateException: broken on purpose
    at order.SequenceTest.testBroken(SequenceTest.java:14)
    Caused by: java.io.IOException: root cause
PASS order.SequenceTest#testAfterBroken (Tms)

4 passed, 1 failed (Tms)
`
		if onePlain != expectedPlain || fourPlain != expectedPlain {
			t.Fatalf("plain output differs from the expected one.\n--threads 1:\n%s\n--threads 4:\n%s", onePlain, fourPlain)
		}
		if !reflect.DeepEqual(oneJSON, fourJSON) || len(fourJSON.Tests) != 5 || fourJSON.Tests[3].Location != "SequenceTest.java:14" {
			t.Fatalf("--json differs between --threads 1 and --threads 4:\n%+v\n%+v", oneJSON, fourJSON)
		}
	})

	t.Run("a failing static initializer leaves other classes intact", func(t *testing.T) {
		dir := project(t, manifest, map[string]string{"src/test/init/BrokenInitTest.java": `package init;

class BrokenInitTest {
    private static final int VALUE = Integer.parseInt("not a number");

    void testOne() {
        assert VALUE == 0;
    }

    void testTwo() {
        assert VALUE == 0;
    }
}
`, "src/test/init/HealthyTest.java": `package init;

class HealthyTest {
    void testOne() {
    }

    void testTwo() {
    }
}
`})
		code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir, "--threads", "4")
		if code != 1 {
			t.Fatalf("expected exit 1, got code=%d out=%q err=%q", code, stdout, stderr)
		}
		for _, expected := range []string{
			"FAIL init.BrokenInitTest#testOne",
			"FAIL init.BrokenInitTest#testTwo",
			"java.lang.ExceptionInInitializerError",
			"PASS init.HealthyTest#testOne",
			"PASS init.HealthyTest#testTwo",
			"2 passed, 2 failed",
		} {
			if !strings.Contains(stdout, expected) {
				t.Fatalf("missing %q in:\n%s", expected, stdout)
			}
		}
	})

	t.Run("refused values", func(t *testing.T) {
		const doesNotCompile = "class NeverCompiledTest {\n"
		dir := project(t, manifest, map[string]string{"src/test/NeverCompiledTest.java": doesNotCompile})
		const refusal = "must be a whole number from 1 to 2147483647"
		for _, value := range []string{"0", "x", "-1", "1.5", "2147483648"} {
			code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir, "--threads", value)
			if code != 2 || !strings.Contains(stderr, strconv.Quote(value)+" for flag -threads: "+refusal) || strings.Contains(stderr, "NeverCompiledTest") {
				t.Fatalf("--threads %s: code=%d out=%q err=%q", value, code, stdout, stderr)
			}
		}
		for _, value := range []string{"0", "-2", "3000000000"} {
			writeJavaFile(t, dir, "moka.toml", manifest+"\n[test]\nthreads = "+value+"\n")
			code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir)
			if code != 1 || !strings.Contains(stderr, "[test] threads = "+value+": "+refusal) || strings.Contains(stderr, "NeverCompiledTest") {
				t.Fatalf("[test] threads = %s: code=%d out=%q err=%q", value, code, stdout, stderr)
			}
		}

		libDir := project(t, "name = \"lib\"\njava = 25\n\n[test]\nthreads = 0\n", map[string]string{"src/main/lib/Lib.java": "package lib;\n\npublic final class Lib {}\n"})
		writeJavaFile(t, dir, "moka.toml", manifest+"\n[dependencies]\nlib = "+strconv.Quote(libDir)+"\n")
		code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir)
		if code != 1 || !strings.Contains(stderr, filepath.Join(libDir, "moka.toml")+": [test] threads = 0: "+refusal) || strings.Contains(stderr, "NeverCompiledTest") {
			t.Fatalf("[test] threads = 0 in a dependency: code=%d out=%q err=%q", code, stdout, stderr)
		}
	})

	t.Run("a test that interrupts main keeps the report", func(t *testing.T) {
		dir := project(t, manifest, map[string]string{"src/test/InterruptTest.java": `class InterruptTest {
    void testInterruptsMain() {
        for (Thread thread : Thread.getAllStackTraces().keySet()) {
            if (thread.getName().equals("main")) {
                thread.interrupt();
            }
        }
    }

    void testAfter() throws InterruptedException {
        Thread.sleep(100);
    }

    void testLast() throws InterruptedException {
        Thread.sleep(100);
    }
}
`})
		code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir, "--threads", "2")
		for _, expected := range []string{"PASS InterruptTest#testInterruptsMain", "PASS InterruptTest#testAfter", "PASS InterruptTest#testLast", "3 passed, 0 failed"} {
			if code != 0 || !strings.Contains(stdout, expected) {
				t.Fatalf("missing %q: code=%d out=%q err=%q", expected, code, stdout, stderr)
			}
		}
	})

	t.Run("the top-level time is wall time", func(t *testing.T) {
		dir := project(t, manifest, map[string]string{"src/test/SleepTest.java": `class SleepTest {
    void testOne() throws InterruptedException {
        Thread.sleep(300);
    }

    void testTwo() throws InterruptedException {
        Thread.sleep(300);
    }

    void testThree() throws InterruptedException {
        Thread.sleep(300);
    }

    void testFour() throws InterruptedException {
        Thread.sleep(300);
    }
}
`})
		runs := [][]string{{"test", dir, "--json", "--threads", "4"}}
		if runtime.NumCPU() >= 4 {
			runs = append([][]string{{"test", dir, "--json"}}, runs...)
		}
		for _, args := range runs {
			code, stdout, stderr := execCLI(t, cacheDir, "", args...)
			var report testJSONReport
			if err := json.Unmarshal([]byte(stdout), &report); err != nil || code != 0 || report.Passed != 4 {
				t.Fatalf("%v: code=%d decode=%v out=%q err=%q", args, code, err, stdout, stderr)
			}
			for _, test := range report.Tests {
				if test.DurationMs < 300 {
					t.Fatalf("%v: %s slept 300 ms but reports %.2f ms", args, test.Method, test.DurationMs)
				}
			}
			if report.DurationMs < 300 || report.DurationMs > 900 {
				t.Fatalf("%v: four 300 ms tests on 4 threads should report 300 to 900 ms of wall time, got %.2f ms", args, report.DurationMs)
			}
		}

		code, stdout, stderr := execCLI(t, cacheDir, "", "test", dir, "--json", "--threads", "1")
		var onOneThread testJSONReport
		if err := json.Unmarshal([]byte(stdout), &onOneThread); err != nil || code != 0 || len(onOneThread.Tests) != 4 {
			t.Fatalf("--threads 1: code=%d decode=%v out=%q err=%q", code, err, stdout, stderr)
		}
		sumMs := 0.0
		for _, test := range onOneThread.Tests {
			sumMs += test.DurationMs
		}
		if math.Abs(onOneThread.DurationMs-sumMs) > 0.05 {
			t.Fatalf("on one thread the run took its tests' time, %.2f ms, but reports %.2f ms", sumMs, onOneThread.DurationMs)
		}

		code, stdout, stderr = execCLI(t, cacheDir, "", "test", dir, "--threads", "4")
		summary := regexp.MustCompile(`4 passed, 0 failed \((\d+\.\d+)ms\)`).FindStringSubmatch(stdout)
		if code != 0 || summary == nil {
			t.Fatalf("plain: code=%d out=%q err=%q", code, stdout, stderr)
		}
		if wallMs, _ := strconv.ParseFloat(summary[1], 64); wallMs < 300 || wallMs > 900 {
			t.Fatalf("four 300 ms tests on 4 threads should report 300 to 900 ms of wall time, got %q", summary[0])
		}
	})
}
