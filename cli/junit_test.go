package main

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoverTestsJUnit5AnnotationsNestedInheritedAndMeta(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	// Stub JUnit 5 annotations locally so this unit test runs completely offline.
	writeJavaFile(t, projectDir, "src/main/org/junit/jupiter/api/Test.java", `package org.junit.jupiter.api;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
@Retention(RetentionPolicy.RUNTIME)
public @interface Test {}
`)
	writeJavaFile(t, projectDir, "src/main/org/junit/jupiter/api/Nested.java", `package org.junit.jupiter.api;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
@Retention(RetentionPolicy.RUNTIME)
public @interface Nested {}
`)
	writeJavaFile(t, projectDir, "src/main/org/junit/jupiter/params/ParameterizedTest.java", `package org.junit.jupiter.params;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
@Retention(RetentionPolicy.RUNTIME)
public @interface ParameterizedTest {}
`)

	// Direct @Test (including method named test* which must NOT double-run in Stage 1).
	writeJavaFile(t, projectDir, "src/test/demo/DirectJUnitTest.java", `package demo;
import org.junit.jupiter.api.Test;
class DirectJUnitTest {
    @Test void testAdds() {}
    @Test void worksWithoutTestPrefix() {}
}
`)
	// Outer class has no direct @Test methods, only @Nested inner class.
	writeJavaFile(t, projectDir, "src/test/demo/NestedOnlyTest.java", `package demo;
import org.junit.jupiter.api.Nested;
import org.junit.jupiter.api.Test;
class NestedOnlyTest {
    @Nested
    class WhenEmpty {
        @Test void rejects() {}
    }
}
`)
	// Abstract base class with @Test inherited by concrete subclass.
	writeJavaFile(t, projectDir, "src/test/demo/BaseContractTest.java", `package demo;
import org.junit.jupiter.api.Test;
abstract class BaseContractTest {
    @Test void contractHolds() {}
}
`)
	writeJavaFile(t, projectDir, "src/test/demo/ConcreteContractTest.java", `package demo;
class ConcreteContractTest extends BaseContractTest {}
`)
	// Custom meta-annotation annotated with @Test.
	writeJavaFile(t, projectDir, "src/test/demo/FastTest.java", `package demo;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import org.junit.jupiter.api.Test;
@Retention(RetentionPolicy.RUNTIME)
@Test
@interface FastTest {}
`)
	writeJavaFile(t, projectDir, "src/test/demo/MetaAnnotatedTest.java", `package demo;
class MetaAnnotatedTest {
    @FastTest void runsViaMeta() {}
}
`)
	// ParameterizedTest only.
	writeJavaFile(t, projectDir, "src/test/demo/ParamOnlyTest.java", `package demo;
import org.junit.jupiter.params.ParameterizedTest;
class ParamOnlyTest {
    @ParameterizedTest void checks(int value) {}
}
`)
	// Plain Stage 1 test class in the same src/test tree.
	writeJavaFile(t, projectDir, "src/test/demo/PlainStageOneTest.java", `package demo;
class PlainStageOneTest {
    void testPlainOnly() {}
}
`)

	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	mainSources, label, hasMain, err := collectMainSourcesIfPresent(projectDir)
	if err != nil || !hasMain {
		t.Fatalf("collectMainSourcesIfPresent failed: hasMain=%v err=%v", hasMain, err)
	}
	mainResult, err := compileSourcesWithInputs(jdk, cacheDir, label, mainSources, CompileOptions{NoDaemon: true}, BuildInputs{}, true)
	if err != nil {
		t.Fatalf("compile main failed: %v", err)
	}
	testSources, hasTests, err := collectTestSources(projectDir)
	if err != nil || !hasTests {
		t.Fatalf("collectTestSources failed: hasTests=%v err=%v", hasTests, err)
	}
	testResult, err := compileSourcesWithInputs(jdk, cacheDir, label+":test", testSources, CompileOptions{NoDaemon: true}, BuildInputs{
		Classpath:       []string{mainResult.ClassesDir},
		ClasspathTokens: []string{"main:" + mainResult.BuildKey},
	}, false)
	if err != nil {
		t.Fatalf("compile test failed: %v", err)
	}

	plainTests, junit, err := discoverTests(testResult.ClassesDir, "")
	if err != nil {
		t.Fatalf("discoverTests failed: %v", err)
	}

	expectedJUnit := []string{
		"demo.ConcreteContractTest",
		"demo.DirectJUnitTest",
		"demo.MetaAnnotatedTest",
		"demo.NestedOnlyTest",
		"demo.ParamOnlyTest",
	}
	if !reflect.DeepEqual(junit.classes, expectedJUnit) {
		t.Fatalf("unexpected junitClasses:\n got: %v\nwant: %v", junit.classes, expectedJUnit)
	}
	if len(plainTests) != 1 || plainTests[0].ClassName != "demo.PlainStageOneTest" || plainTests[0].MethodName != "testPlainOnly" {
		t.Fatalf("unexpected plainTests: %+v", plainTests)
	}
	for _, tc := range []struct {
		filter string
		want   []string
	}{
		{"DirectJUnitTest#testAdds", []string{"demo.DirectJUnitTest#testAdds"}},
		{"demo.DirectJUnitTest.testAdds", []string{"demo.DirectJUnitTest#testAdds"}},
		{"DirectJUnitTest#test", []string{"demo.DirectJUnitTest"}},
		{"ConcreteContractTest#contractHolds", []string{"demo.ConcreteContractTest"}},
		{"NestedOnlyTest", []string{"demo.NestedOnlyTest"}},
		{"demo.ParamOnlyTest#checks", []string{"demo.ParamOnlyTest"}},
		{"MetaAnnotatedTest#runsViaMeta", []string{"demo.MetaAnnotatedTest"}},
		{"Test", nil},
		{"contractHolds", nil},
	} {
		_, filtered, err := discoverTests(testResult.ClassesDir, tc.filter)
		if err != nil || !reflect.DeepEqual(filtered.selectors, tc.want) {
			t.Errorf("filter %q: selectors = %v, want %v (err=%v)", tc.filter, filtered.selectors, tc.want, err)
		}
	}

	// Running moka test without LauncherFactory on classpath gives an actionable error.
	exitCode, _, stderr := execCLI(t, cacheDir, "", "test", "--no-daemon", projectDir)
	if exitCode == 0 || !strings.Contains(stderr, "junit-platform-launcher") {
		t.Fatalf("expected missing launcher error, got code=%d stderr=%q", exitCode, stderr)
	}
}

func TestTestMavenScopeIsolationLockfileAndCompanions(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}

	// Build a tiny helper JAR and stub JUnit companion JARs served from an in-process Maven repo.
	helperJar := buildTestHelperJar(t, jdk, cacheDir, "testhelper/Helper.java", `package testhelper;
public final class Helper {
    public static int fortyTwo() { return 42; }
}
`)
	emptyJar := buildEmptyJar(t)

	const testHelperPOM = `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>com.example</groupId>
  <artifactId>test-helper</artifactId>
  <version>1.0.0</version>
</project>`

	const jupiterAPIPOM = `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.junit.jupiter</groupId>
  <artifactId>junit-jupiter-api</artifactId>
  <version>5.11.4</version>
</project>`

	const jupiterEnginePOM = `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.junit.jupiter</groupId>
  <artifactId>junit-jupiter-engine</artifactId>
  <version>5.11.4</version>
  <dependencies>
    <dependency>
      <groupId>org.junit.platform</groupId>
      <artifactId>junit-platform-engine</artifactId>
      <version>1.11.4</version>
    </dependency>
  </dependencies>
</project>`

	const platformEnginePOM = `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.junit.platform</groupId>
  <artifactId>junit-platform-engine</artifactId>
  <version>1.11.4</version>
</project>`

	const platformLauncherPOM = `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.junit.platform</groupId>
  <artifactId>junit-platform-launcher</artifactId>
  <version>1.11.4</version>
</project>`

	repo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/com/example/test-helper/1.0.0/test-helper-1.0.0.pom":
			_, _ = w.Write([]byte(testHelperPOM))
		case "/com/example/test-helper/1.0.0/test-helper-1.0.0.jar":
			_, _ = w.Write(helperJar)
		case "/org/junit/jupiter/junit-jupiter-api/5.11.4/junit-jupiter-api-5.11.4.pom":
			_, _ = w.Write([]byte(jupiterAPIPOM))
		case "/org/junit/jupiter/junit-jupiter-api/5.11.4/junit-jupiter-api-5.11.4.jar":
			_, _ = w.Write(emptyJar)
		case "/org/junit/jupiter/junit-jupiter-engine/5.11.4/junit-jupiter-engine-5.11.4.pom":
			_, _ = w.Write([]byte(jupiterEnginePOM))
		case "/org/junit/jupiter/junit-jupiter-engine/5.11.4/junit-jupiter-engine-5.11.4.jar":
			_, _ = w.Write(emptyJar)
		case "/org/junit/platform/junit-platform-engine/1.11.4/junit-platform-engine-1.11.4.pom":
			_, _ = w.Write([]byte(platformEnginePOM))
		case "/org/junit/platform/junit-platform-engine/1.11.4/junit-platform-engine-1.11.4.jar":
			_, _ = w.Write(emptyJar)
		case "/org/junit/platform/junit-platform-launcher/1.11.4/junit-platform-launcher-1.11.4.pom":
			_, _ = w.Write([]byte(platformLauncherPOM))
		case "/org/junit/platform/junit-platform-launcher/1.11.4/junit-platform-launcher-1.11.4.jar":
			_, _ = w.Write(emptyJar)
		default:
			http.NotFound(w, r)
		}
	}))
	defer repo.Close()

	t.Setenv("MOKA_MAVEN_REPO", repo.URL)

	appDir := t.TempDir()
	writeJavaFile(t, appDir, "moka.toml", "name = \"app\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println("ok"); }
}
`)
	writeJavaFile(t, appDir, "src/test/app/HelperTest.java", `package app;
import testhelper.Helper;
class HelperTest {
    void testUsesTestMaven() {
        assert Helper.fortyTwo() == 42;
    }
}
`)

	originalWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(appDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWorkDir) }()

	// moka add --test group:artifact:version writes [test.maven] and [[test_maven]].
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "add", "--test", "com.example:test-helper:1.0.0")
	if exitCode != 0 || !strings.Contains(stdout, "added test com.example:test-helper:1.0.0") {
		t.Fatalf("moka add --test maven failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	manifestBytes, err := os.ReadFile(filepath.Join(appDir, "moka.toml"))
	if err != nil || !strings.Contains(string(manifestBytes), "[test.maven]") {
		t.Fatalf("expected [test.maven] in moka.toml, err=%v content=%s", err, string(manifestBytes))
	}
	lockBytes, err := os.ReadFile(filepath.Join(appDir, "moka.lock"))
	if err != nil || !strings.Contains(string(lockBytes), "[[test_maven]]") {
		t.Fatalf("expected [[test_maven]] in moka.lock, err=%v content=%s", err, string(lockBytes))
	}

	// moka test compiles and passes using [test.maven].
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", "--no-daemon")
	if exitCode != 0 || !strings.Contains(stdout, "PASS app.HelperTest#testUsesTestMaven") {
		t.Fatalf("moka test with test.maven failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// moka deps lists test-maven.
	exitCode, depsOut, stderr := execCLI(t, cacheDir, "", "deps")
	if exitCode != 0 || !strings.Contains(depsOut, "test-maven") {
		t.Fatalf("expected test-maven in moka deps: code=%d out=%q err=%q", exitCode, depsOut, stderr)
	}

	// moka build fat JAR must NOT include test-maven classes.
	fatJar := filepath.Join(appDir, "app.jar")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "--no-daemon", "-o", fatJar)
	if exitCode != 0 {
		t.Fatalf("moka build failed: code=%d err=%q", exitCode, stderr)
	}
	jarReader, err := zip.OpenReader(fatJar)
	if err != nil {
		t.Fatal(err)
	}
	defer jarReader.Close()
	for _, entry := range jarReader.File {
		if strings.HasPrefix(entry.Name, "testhelper/") {
			t.Fatalf("test.maven artifact leaked into fat JAR: %s", entry.Name)
		}
	}

	// Adding junit-jupiter-api auto-resolves junit-jupiter-engine and junit-platform-launcher into [[test_maven]].
	exitCode, _, stderr = execCLI(t, cacheDir, "", "add", "--test", "org.junit.jupiter:junit-jupiter-api:5.11.4")
	if exitCode != 0 {
		t.Fatalf("moka add --test junit-jupiter-api failed: code=%d err=%q", exitCode, stderr)
	}
	lockBytes, err = os.ReadFile(filepath.Join(appDir, "moka.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lockText := string(lockBytes)
	for _, expected := range []string{
		"org.junit.jupiter:junit-jupiter-api:5.11.4",
		"org.junit.jupiter:junit-jupiter-engine:5.11.4",
		"org.junit.platform:junit-platform-engine:1.11.4",
		"org.junit.platform:junit-platform-launcher:1.11.4",
	} {
		if !strings.Contains(lockText, expected) {
			t.Fatalf("expected companion %q in moka.lock:\n%s", expected, lockText)
		}
	}
}

func buildTestHelperJar(t *testing.T, jdk JDK, cacheDir, relPath, source string) []byte {
	t.Helper()
	srcDir := t.TempDir()
	writeJavaFile(t, srcDir, "src/main/"+relPath, source)
	res, err := compileTargetWithInputs(jdk, cacheDir, srcDir, CompileOptions{NoDaemon: true}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile helper jar source: %v", err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err = filepath.WalkDir(res.ClassesDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		rel, relErr := filepath.Rel(res.ClassesDir, path)
		if relErr != nil {
			return relErr
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		w, createErr := zw.Create(filepath.ToSlash(rel))
		if createErr != nil {
			return createErr
		}
		_, writeErr := w.Write(data)
		return writeErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildEmptyJar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("Manifest-Version: 1.0\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
