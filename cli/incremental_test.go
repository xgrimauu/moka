package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIncrementalMethodBodyEditCompilesOnlyOneFile(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("world") + ":" + MathUtil.square(4) + ":" + ExtraA.tag() + ":" + ExtraB.tag());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    private static final String PREFIX = "hello";
    public static String greet(String name) {
        return PREFIX + " " + name;
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/MathUtil.java", `package app;
public class MathUtil {
    public static int square(int x) { return x * x; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/ExtraA.java", `package app;
public class ExtraA {
    public static String tag() { return "A"; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/ExtraB.java", `package app;
public class ExtraB {
    public static String tag() { return "B"; }
}
`)

	// Initial full compile.
	initialResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if initialResult.Incremental || initialResult.CompiledFiles != 5 {
		t.Fatalf("expected full compile of 5 files, got incremental=%v compiled=%d", initialResult.Incremental, initialResult.CompiledFiles)
	}

	// Edit only Greeter.java's private constant and method body -> ABI unchanged -> only 1/5 compiled.
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    private static final String PREFIX = "hola";
    private static String helper(String s) { return s.toUpperCase(); }
    public static String greet(String name) {
        String tmp = helper(name);
        return PREFIX + " " + tmp;
    }
}
`)

	incrementalResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("incremental compile: %v", err)
	}
	if !incrementalResult.Incremental || incrementalResult.CompiledFiles != 1 || incrementalResult.FileCount != 5 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", incrementalResult.Incremental, incrementalResult.CompiledFiles, incrementalResult.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola WORLD:16:A:B" {
		t.Fatalf("unexpected run output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalAnnotatedPackages(t *testing.T) {
	dir, cache := t.TempDir(), t.TempDir()
	for _, pkg := range []string{"a", "b"} {
		writeJavaFile(t, dir, "src/main/"+pkg+"/package-info.java", `@Deprecated package `+pkg+`;`)
	}
	writeJavaFile(t, dir, "src/main/a/Main.java", `package a;
public class Main {
    public static void main(String[] args) {
        assert Main.class.getPackage().isAnnotationPresent(Deprecated.class);
        assert b.Helper.class.getPackage().isAnnotationPresent(Deprecated.class);
        System.out.println(b.Helper.value());
    }
}`)
	for _, value := range []string{"1", "2"} {
		writeJavaFile(t, dir, "src/main/b/Helper.java", `package b;
public class Helper { public static int value() { return `+value+`; } }`)
		code, stdout, stderr := execCLI(t, cache, "", "run", "--timing", "--jvm-arg=-ea", dir)
		if code != 0 || strings.TrimSpace(stdout) != value {
			t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if value == "2" && !strings.Contains(stderr, "1/4 files") {
			t.Fatalf("expected only Helper.java to recompile: %s", stderr)
		}
	}
}

func TestIncrementalPreservesModuleDescriptor(t *testing.T) {
	dir, cache := t.TempDir(), t.TempDir()
	writeJavaFile(t, dir, "src/main/module-info.java", `module example { exports example; }`)
	writeJavaFile(t, dir, "src/main/example/Other.java", `package example; class Other {}`)
	for _, value := range []string{"1", "2"} {
		out := t.TempDir()
		writeJavaFile(t, dir, "src/main/example/Lib.java", `package example;
public class Lib { public int value() { return `+value+`; } }`)
		code, _, stderr := execCLI(t, cache, "", "build", "--timing", "-o", out, dir)
		if code != 0 {
			t.Fatal(stderr)
		}
		if _, err := os.Stat(filepath.Join(out, "module-info.class")); err != nil {
			t.Fatalf("missing module descriptor: %v; %s", err, stderr)
		}
	}
}

func TestIncrementalABIChangePropagatesToDependents(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("world"));
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    public static String greet(String name) { return "hi " + name; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated1.java", `package app;
public class Unrelated1 { public static int v() { return 1; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated2.java", `package app;
public class Unrelated2 { public static int v() { return 2; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated3.java", `package app;
public class Unrelated3 { public static int v() { return 3; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated4.java", `package app;
public class Unrelated4 { public static int v() { return 4; } }
`)

	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	// Break Greeter.greet's signature without updating Main.java -> must fail compiling Main.java.
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    public static String greet(String name, int times) { return name.repeat(times); }
}
`)
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err == nil {
		t.Fatal("expected compilation failure in dependent Main.java after breaking Greeter signature")
	} else if !strings.Contains(err.Error(), "Main.java") {
		t.Fatalf("expected error in Main.java, got: %v", err)
	}

	// Now fix Main.java too -> incremental compile of 2/6 files succeeds.
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("go", 2));
    }
}
`)
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile after fixing caller: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 2 {
		t.Fatalf("expected incremental compile of 2/6 files, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "gogo" {
		t.Fatalf("unexpected output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalCompileTimeConstantRecompilesCallers(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Constants.java", `package app;
public class Constants {
    public static final String VERSION = "v1";
}
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Constants.VERSION);
    }
}
`)
	for _, className := range []string{"U1", "U2", "U3", "U4"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; public class "+className+" {}")
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "v1" {
		t.Fatalf("initial run: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Change inlined compile-time constant -> must recompile Main.java so it does not print stale "v1".
	writeJavaFile(t, projDir, "src/main/app/Constants.java", `package app;
public class Constants {
    public static final String VERSION = "v2";
}
`)

	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile after constant change: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 2 {
		t.Fatalf("expected incremental compile of 2/6 files (Constants + Main), got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "v2" {
		t.Fatalf("expected updated constant v2, got code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalNewTypeMatchesCleanCompile(t *testing.T) {
	for _, change := range []string{"add file", "move package", "make public"} {
		t.Run(change, func(t *testing.T) {
			dir, cache := t.TempDir(), t.TempDir()
			writeJavaFile(t, dir, "src/main/Main.java", `import a.*;
import b.*;
class Main { Message m; }`)
			writeJavaFile(t, dir, "src/main/a/Message.java", "package a; public class Message {}")
			writeJavaFile(t, dir, "src/main/b/Other.java", "package b; public class Other {}")
			// Leave enough unrelated files to exercise the incremental path.
			for _, name := range []string{"One", "Two", "Three", "Four"} {
				writeJavaFile(t, dir, "src/main/"+name+".java", "class "+name+" {}")
			}
			if change == "move package" {
				writeJavaFile(t, dir, "src/main/Message.java", "package c; public class Message {}")
			} else if change == "make public" {
				writeJavaFile(t, dir, "src/main/Message.java", "package b; class Message {}")
			}
			build := func(cache string, flags ...string) (int, string) {
				args := []string{"build", "-o", filepath.Join(dir, "app.jar"), dir}
				code, _, stderr := execCLI(t, cache, "", append(args, flags...)...)
				return code, stderr
			}
			if code, stderr := build(cache); code != 0 {
				t.Fatal(stderr)
			}
			writeJavaFile(t, dir, "src/main/Message.java", "package b; public class Message {}")
			if code, stderr := build(t.TempDir(), "--no-cache", "--no-daemon"); code == 0 || !strings.Contains(stderr, "Main.java") {
				t.Fatalf("clean build should reject ambiguous Message: %d %s", code, stderr)
			}
			if code, stderr := build(cache, "--timing"); code == 0 || !strings.Contains(stderr, "Main.java") {
				t.Fatalf("incremental build disagrees with clean javac: %d %s", code, stderr)
			}
		})
	}
}

// javac inlines a constant into a case label or an annotation value without referencing its class,
// so the users must be found by name.
func TestIncrementalRecompilesInlinedConstantUsers(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	projDir := t.TempDir()
	constsPath := writeJavaFile(t, projDir, "src/main/app/Consts.java", "package app;\npublic class Consts { public static final int N = 1; public static final String V = \"v1\"; }\n")
	writeJavaFile(t, projDir, "src/main/app/Label.java", `package app;
@java.lang.annotation.Retention(java.lang.annotation.RetentionPolicy.RUNTIME)
public @interface Label { String value(); }
`)
	writeJavaFile(t, projDir, "src/main/app/Switcher.java", `package app;
public class Switcher {
    public static String name(int code) { switch (code) { case Consts.N: return "match"; default: return "miss"; } }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Annotated.java", "package app;\npublic class Annotated { @Label(Consts.V) public void run() {} }\n")
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) throws Exception {
        System.out.println(Switcher.name(2) + " " + Annotated.class.getMethod("run").getAnnotation(Label.class).value());
    }
}
`)
	for _, className := range []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(constsPath, []byte("package app;\npublic class Consts { public static final int N = 2; public static final String V = \"v2\"; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile after constant change: %v", err)
	}
	if !result.Incremental {
		t.Fatalf("expected an incremental compile, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, BuildInputs{})
	if got := runJava(t, jdk, "-cp", result.ClassesDir, "app.Main"); got != "match v2" {
		t.Fatalf("unexpected output %q", got)
	}
}

// A static import spells the owner's name; an inherited qualifier spells only the subtype's.
func TestIncrementalRecompilesStaticImportAndInheritedConstantUsers(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	projDir := t.TempDir()
	constsPath := writeJavaFile(t, projDir, "src/main/app/Consts.java", "package app;\npublic class Consts { public static final int N = 1; }\n")
	writeJavaFile(t, projDir, "src/main/app/Sub.java", "package app;\npublic class Sub extends Consts {}\n")
	writeJavaFile(t, projDir, "src/main/app/StaticUser.java", `package app;
import static app.Consts.N;
public class StaticUser {
    public static String name(int code) { switch (code) { case N: return "match"; default: return "miss"; } }
}
`)
	writeJavaFile(t, projDir, "src/main/app/SubUser.java", `package app;
public class SubUser {
    public static String name(int code) { switch (code) { case Sub.N: return "match"; default: return "miss"; } }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(StaticUser.name(2) + " " + SubUser.name(2)); }
}
`)
	for _, className := range []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(constsPath, []byte("package app;\npublic class Consts { public static final int N = 2; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile after constant change: %v", err)
	}
	if !result.Incremental {
		t.Fatalf("expected an incremental compile, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, BuildInputs{})
	if got := runJava(t, jdk, "-cp", result.ClassesDir, "app.Main"); got != "match match" {
		t.Fatalf("unexpected output %q", got)
	}
}

// Sub.N in a case label changes when Sub's superclass changes, or when Sub gains its own N that
// shadows the inherited one, though no existing constant changed.
func TestIncrementalRecompilesInheritedConstantUsersOnHierarchyEdit(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/A.java", "package app;\npublic class A { public static final int N = 1; }\n")
	writeJavaFile(t, projDir, "src/main/app/B.java", "package app;\npublic class B { public static final int N = 2; }\n")
	subPath := writeJavaFile(t, projDir, "src/main/app/Sub.java", "package app;\npublic class Sub extends A {}\n")
	writeJavaFile(t, projDir, "src/main/app/SubUser.java", `package app;
public class SubUser {
    public static String name(int code) { switch (code) { case Sub.N: return "match"; default: return "miss"; } }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(SubUser.name(2) + " " + SubUser.name(3)); }
}
`)
	for _, className := range []string{"F1", "F2", "F3", "F4", "F5"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	for _, step := range []struct{ sub, want string }{
		{"package app;\npublic class Sub extends B {}\n", "match miss"},
		{"package app;\npublic class Sub extends B { public static final int N = 3; }\n", "miss match"},
	} {
		if err := os.WriteFile(subPath, []byte(step.sub), 0o644); err != nil {
			t.Fatal(err)
		}
		result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
		if err != nil {
			t.Fatalf("compile %q: %v", step.sub, err)
		}
		if !result.Incremental {
			t.Fatalf("%q: expected an incremental compile, got incremental=%v compiled=%d/%d", step.sub, result.Incremental, result.CompiledFiles, result.FileCount)
		}
		assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, BuildInputs{})
		if got := runJava(t, jdk, "-cp", result.ClassesDir, "app.Main"); got != step.want {
			t.Fatalf("%q: got %q, want %q", step.sub, got, step.want)
		}
	}
}

// Sub.Inner.N reaches a member class of Consts through Sub, a subtype of its enclosing class, and
// names neither Consts nor a class that references it.
func TestIncrementalRecompilesMemberClassConstantUsersThroughSubtype(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	projDir := t.TempDir()
	constsPath := writeJavaFile(t, projDir, "src/main/app/Consts.java", "package app;\npublic class Consts { public static class Inner { public static final int N = 1; } }\n")
	subPath := writeJavaFile(t, projDir, "src/main/app/Sub.java", "package app;\npublic class Sub extends Consts {}\n")
	writeJavaFile(t, projDir, "src/main/app/SubUser.java", `package app;
public class SubUser {
    public static String name(int code) { switch (code) { case Sub.Inner.N: return "match"; default: return "miss"; } }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(SubUser.name(2) + " " + SubUser.name(3)); }
}
`)
	for _, className := range []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	for _, step := range []struct {
		path, source, want string
		incremental        bool
	}{
		{constsPath, "package app;\npublic class Consts { public static class Inner { public static final int N = 2; } }\n", "match miss", true},
		// A new member class of Sub shadows the inherited Consts.Inner. A new class falls back to a full build.
		{subPath, "package app;\npublic class Sub extends Consts { public static class Inner { public static final int N = 3; } }\n", "miss match", false},
	} {
		if err := os.WriteFile(step.path, []byte(step.source), 0o644); err != nil {
			t.Fatal(err)
		}
		result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
		if err != nil {
			t.Fatalf("compile %q: %v", step.source, err)
		}
		if step.incremental && !result.Incremental {
			t.Fatalf("%q: expected an incremental compile, got incremental=%v compiled=%d/%d", step.source, result.Incremental, result.CompiledFiles, result.FileCount)
		}
		assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, BuildInputs{})
		if got := runJava(t, jdk, "-cp", result.ClassesDir, "app.Main"); got != step.want {
			t.Fatalf("%q: got %q, want %q", step.source, got, step.want)
		}
	}
}

// An incremental build derives its entry's digest from the bytes it validated and compiled, so the
// entry must validate: the next edit builds on it incrementally and an unchanged build hits it.
func TestIncrementalEntryValidates(t *testing.T) {
	jdk, cacheDir, _ := newIncrementalCaches(t)
	projDir := t.TempDir()
	helperPath := writeJavaFile(t, projDir, "src/main/app/Helper.java", "package app;\npublic class Helper { static int v() { return 0; } }\n")
	writeJavaFile(t, projDir, "src/main/app/Main.java", "package app;\npublic class Main { public static void main(String[] a) { System.out.println(Helper.v()); } }\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	for _, value := range []string{"1", "2"} {
		if err := os.WriteFile(helperPath, []byte("package app;\npublic class Helper { static int v() { return "+value+"; } }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
		if err != nil {
			t.Fatalf("compile %s: %v", value, err)
		}
		if !result.Incremental {
			t.Fatalf("edit %s: expected an incremental compile, got compiled=%d/%d", value, result.CompiledFiles, result.FileCount)
		}
		if got := runJava(t, jdk, "-cp", result.ClassesDir, "app.Main"); got != value {
			t.Fatalf("edit %s: got %q", value, got)
		}
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.CacheHit {
		t.Fatal("expected a cache hit on the incremental entry")
	}
}

func TestIncrementalFileDeletionFallsBackSoundly(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(Dep.v()); }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Dep.java", `package app;
public class Dep { public static String v() { return "ok"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Other.java", `package app;
public class Other {}
`)

	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if err := os.Remove(filepath.Join(projDir, "src/main/app/Dep.java")); err != nil {
		t.Fatal(err)
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err == nil {
		t.Fatal("expected compile error after deleting referenced Dep.java")
	}
}

func TestIncrementalFlatLayoutWithoutPackageDirs(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	// Flat layout: files directly in src/main with package com.flat.
	writeJavaFile(t, projDir, "src/main/Main.java", `package com.flat;
public class Main {
    public static void main(String[] args) { System.out.println(Service.msg()); }
}
`)
	writeJavaFile(t, projDir, "src/main/Service.java", `package com.flat;
public class Service { public static String msg() { return "one"; } }
`)
	writeJavaFile(t, projDir, "src/main/A.java", `package com.flat; public class A {}`)
	writeJavaFile(t, projDir, "src/main/B.java", `package com.flat; public class B {}`)
	writeJavaFile(t, projDir, "src/main/C.java", `package com.flat; public class C {}`)

	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	writeJavaFile(t, projDir, "src/main/Service.java", `package com.flat;
public class Service { public static String msg() { return "two"; } }
`)
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("incremental compile on flat layout: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "two" {
		t.Fatalf("unexpected run output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestExtractJavaPackage(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"package com.example.app;\nclass A {}", "com.example.app"},
		{"// comment\n/* block\npackage fake; */\npackage foo.bar;\nclass B {}", "foo.bar"},
		{"@NullMarked\npackage org.jsoup;\nimport org.jspecify.annotations.NullMarked;", "org.jsoup"},
		{`@x.A(values = {"package fake;", ")", "\""}, nested = @B(')'))
		  /* package wrong; */ @Deprecated package a /* comment */ . b;`, "a.b"},
		{`@Foo("package wrong;") class Plain {}`, ""},
		{"public class DefaultPkg {}", ""},
		{"packageName = 1;", ""},
	}
	for _, testCase := range cases {
		if got := extractJavaPackage([]byte(testCase.src)); got != testCase.want {
			t.Errorf("extractJavaPackage(%q) = %q, want %q", testCase.src, got, testCase.want)
		}
	}
}

func TestIncrementalWithAnnotationProcessor(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	annotationJarBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/apt/Tag.java": `package com.inc.apt;
import java.lang.annotation.*;
@Retention(RetentionPolicy.CLASS)
@Target(ElementType.TYPE)
public @interface Tag { String value(); }
`,
	}, nil)
	annotationJarPath := filepath.Join(t.TempDir(), "tag-api.jar")
	if err := os.WriteFile(annotationJarPath, annotationJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	processorJarBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/apt/TagProcessor.java": `package com.inc.apt;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.tools.JavaFileObject;

@SupportedAnnotationTypes("com.inc.apt.Tag")
@SupportedSourceVersion(SourceVersion.RELEASE_17)
public final class TagProcessor extends AbstractProcessor {
    private boolean done;
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        if (done) return false;
        for (Element el : roundEnv.getElementsAnnotatedWith(Tag.class)) {
            Tag tag = el.getAnnotation(Tag.class);
            try {
                JavaFileObject f = processingEnv.getFiler().createSourceFile("app.GeneratedTag");
                try (Writer w = f.openWriter()) {
                    w.write("package app; public final class GeneratedTag { public static String value() { return \"" + tag.value() + "\"; } }\n");
                }
                done = true;
            } catch (IOException e) {
                throw new UncheckedIOException(e);
            }
        }
        return true;
    }
}
`,
	}, map[string]string{
		"META-INF/services/javax.annotation.processing.Processor": "com.inc.apt.TagProcessor\n",
	}, annotationJarPath)
	processorJarPath := filepath.Join(t.TempDir(), "tag-proc.jar")
	if err := os.WriteFile(processorJarPath, processorJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.apt.Tag;
@Tag("v1")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedTag.value() + ":" + Helper.label());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Helper.java", `package app;
public class Helper { public static String label() { return "one"; } }
`)
	for _, className := range []string{"A", "B", "C"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; public class "+className+" {}")
	}

	inputs := BuildInputs{
		Classpath:       []string{annotationJarPath},
		ClasspathTokens: []string{"jar:tag-api"},
		ProcessorPath:   []string{processorJarPath, annotationJarPath},
		ProcessorTokens: []string{"proc:tag-proc"},
	}

	// 1. Initial full compile generates app.GeneratedTag.
	initialResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if initialResult.Incremental {
		t.Fatal("expected initial full compile")
	}

	// 2. Edit Helper.java body -> incremental compile of 1/5 files, GeneratedTag preserved!
	writeJavaFile(t, projDir, "src/main/app/Helper.java", `package app;
public class Helper { public static String label() { return "two"; } }
`)
	incrementalResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("incremental compile on Helper.java: %v", err)
	}
	if !incrementalResult.Incremental || incrementalResult.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", incrementalResult.Incremental, incrementalResult.CompiledFiles, incrementalResult.FileCount)
	}
	if _, err := os.Stat(filepath.Join(incrementalResult.ClassesDir, "app", "GeneratedTag.class")); err != nil {
		t.Fatalf("expected GeneratedTag.class to be preserved: %v", err)
	}

	// 3. Edit @Tag("v1") -> @Tag("v2") on Main.java -> AnnotationHash changes -> falls back to full compile and regenerates GeneratedTag!
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.apt.Tag;
@Tag("v2")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedTag.value() + ":" + Helper.label());
    }
}
`)
	fallbackResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after annotation edit: %v", err)
	}
	if fallbackResult.Incremental {
		t.Fatalf("expected full compile fallback after annotation change with active processor, got incremental=%v", fallbackResult.Incremental)
	}
}

const svcAPISources = `package com.inc.svc;
public interface Codec { String describe(); }
`

// buildSvcProcessor writes the com.inc.svc API jar (Codec plus the given annotation with the given
// retention policy) and a jar with one processor, and returns the inputs a project needs to use them.
func buildSvcProcessor(t *testing.T, jdk JDK, annotation, retention, processorName, processorSource string) (BuildInputs, string) {
	t.Helper()
	dir := t.TempDir()
	apiJar := filepath.Join(dir, "svc-api.jar")
	apiBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/svc/Codec.java": svcAPISources,
		"com/inc/svc/" + annotation + ".java": `package com.inc.svc;
import java.lang.annotation.*;
@Retention(RetentionPolicy.` + retention + `)
@Target(ElementType.TYPE)
public @interface ` + annotation + ` { Class<?>[] value() default {}; }
`,
	}, nil)
	if err := os.WriteFile(apiJar, apiBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	processorJar := filepath.Join(dir, "svc-proc.jar")
	processorBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/svc/" + processorName + ".java": processorSource,
	}, map[string]string{
		"META-INF/services/javax.annotation.processing.Processor": "com.inc.svc." + processorName + "\n",
	}, apiJar)
	if err := os.WriteFile(processorJar, processorBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return BuildInputs{
		Classpath:       []string{apiJar},
		ClasspathTokens: []string{"jar:svc-api"},
		ProcessorPath:   []string{processorJar, apiJar},
		ProcessorTokens: []string{"proc:" + processorName},
	}, apiJar
}

// assertSameAsFullBuild compiles projDir from scratch in refCacheDir and requires classesDir to hold
// the same files with the same bytes.
func assertSameAsFullBuild(t *testing.T, jdk JDK, refCacheDir, projDir, classesDir string, inputs BuildInputs) {
	t.Helper()
	full, err := compileTargetWithInputs(jdk, refCacheDir, projDir, CompileOptions{NoCache: true}, inputs)
	if err != nil {
		t.Fatalf("reference full build: %v", err)
	}
	assertSameFiles(t, full.ClassesDir, classesDir)
}

// assertSameFiles requires gotDir to hold the files of wantDir with the same bytes, and no others.
func assertSameFiles(t *testing.T, wantDir, gotDir string) {
	t.Helper()
	want, got := readTreeFiles(t, wantDir), readTreeFiles(t, gotDir)
	for relPath, wantBytes := range want {
		gotBytes, ok := got[relPath]
		if !ok {
			t.Errorf("incremental output lacks %s", relPath)
		} else if string(gotBytes) != string(wantBytes) {
			t.Errorf("incremental output differs from full build in %s", relPath)
		}
	}
	for relPath := range got {
		if _, ok := want[relPath]; !ok {
			t.Errorf("incremental output has extra file %s", relPath)
		}
	}
}

func readTreeFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	err := filepath.WalkDir(dir, func(filePath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(dir, filePath)
		files[filepath.ToSlash(relPath)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func runJava(t *testing.T, jdk JDK, args ...string) string {
	t.Helper()
	out, err := exec.Command(jdk.Java, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("java %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newIncrementalCaches(t *testing.T) (JDK, string, string) {
	t.Helper()
	jdk, err := detectJDK()
	if err != nil {
		t.Fatal(err)
	}
	cacheDir, refCacheDir := t.TempDir(), t.TempDir()
	t.Cleanup(func() {
		_, _ = stopDaemon(jdk, cacheDir)
		_, _ = stopDaemon(jdk, refCacheDir)
	})
	return jdk, cacheDir, refCacheDir
}

func appendLine(t *testing.T, filePath, line string) {
	t.Helper()
	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, append(data, line+"\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Issue #10: like avaje's @Json.Import, a processor generates a class for a type named in an
// annotation and registers it in META-INF/services. Edits elsewhere must keep the services file.
func TestIncrementalKeepsProcessorServicesFile(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildSvcProcessor(t, jdk, "Register", "CLASS", "RegisterProcessor", `package com.inc.svc;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.lang.model.type.*;
import javax.tools.*;

@SupportedAnnotationTypes("com.inc.svc.Register")
public final class RegisterProcessor extends AbstractProcessor {
    private final List<String> generated = new ArrayList<>();
    @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        try {
            for (Element el : roundEnv.getElementsAnnotatedWith(Register.class)) {
                List<? extends TypeMirror> types = List.of();
                try { el.getAnnotation(Register.class).value(); } catch (MirroredTypesException e) { types = e.getTypeMirrors(); }
                for (TypeMirror type : types) {
                    TypeElement target = (TypeElement) processingEnv.getTypeUtils().asElement(type);
                    String pkg = processingEnv.getElementUtils().getPackageOf(target).getQualifiedName().toString();
                    String name = target.getSimpleName() + "Codec";
                    try (Writer w = processingEnv.getFiler().createSourceFile(pkg + "." + name, el).openWriter()) {
                        w.write("package " + pkg + "; public final class " + name + " implements com.inc.svc.Codec { public String describe() { return \"codec for " + target.getSimpleName() + "\"; } }\n");
                    }
                    generated.add(pkg + "." + name);
                }
            }
            if (roundEnv.processingOver() && !generated.isEmpty()) {
                FileObject services = processingEnv.getFiler().createResource(StandardLocation.CLASS_OUTPUT, "", "META-INF/services/com.inc.svc.Codec");
                try (Writer w = services.openWriter()) {
                    for (String name : generated) w.write(name + "\n");
                }
            }
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        return true;
    }
}
`)

	projDir := t.TempDir()
	mainPath := writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.svc.Codec;
import java.util.ServiceLoader;
public class Main {
    public static void main(String[] args) {
        for (Codec codec : ServiceLoader.load(Codec.class)) System.out.println(codec.describe() + " " + new Point(1, 2));
    }
}
`)
	pointPath := writeJavaFile(t, projDir, "src/main/app/Point.java", "package app;\npublic record Point(int x, int y) {}\n")
	writeJavaFile(t, projDir, "src/main/app/Imports.java", "package app;\n@com.inc.svc.Register(Point.class)\nfinal class Imports {}\n")
	for _, className := range []string{"A", "B"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}

	// Serve both jars from a local Maven repository so `moka build` and `moka run` resolve them.
	apiBytes, err := os.ReadFile(apiJar)
	if err != nil {
		t.Fatal(err)
	}
	processorBytes, err := os.ReadFile(inputs.ProcessorPath[0])
	if err != nil {
		t.Fatal(err)
	}
	repo := map[string][]byte{
		"/com/inc/svc-api/1.0.0/svc-api-1.0.0.pom":   []byte(`<project><groupId>com.inc</groupId><artifactId>svc-api</artifactId><version>1.0.0</version></project>`),
		"/com/inc/svc-api/1.0.0/svc-api-1.0.0.jar":   apiBytes,
		"/com/inc/svc-proc/1.0.0/svc-proc-1.0.0.pom": []byte(`<project><groupId>com.inc</groupId><artifactId>svc-proc</artifactId><version>1.0.0</version><dependencies><dependency><groupId>com.inc</groupId><artifactId>svc-api</artifactId><version>1.0.0</version></dependency></dependencies></project>`),
		"/com/inc/svc-proc/1.0.0/svc-proc-1.0.0.jar": processorBytes,
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, ok := repo[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		_, _ = writer.Write(data)
	}))
	t.Cleanup(server.Close)
	t.Setenv("MOKA_MAVEN_REPO", server.URL)
	writeJavaFile(t, projDir, "moka.toml", "org = \"com.example\"\nname = \"svc\"\njava = 25\nmain = \"app.Main\"\n\n[maven]\n\"com.inc:svc-api\" = \"1.0.0\"\n\n[processors]\n\"com.inc:svc-proc\" = \"1.0.0\"\n")

	if code, _, stderr := execCLI(t, cacheDir, "", "build", "-o", filepath.Join(t.TempDir(), "out"), projDir); code != 0 {
		t.Fatalf("initial build: %s", stderr)
	}
	for _, edited := range []string{mainPath, pointPath} {
		name := filepath.Base(edited)
		appendLine(t, edited, "// touch")
		incOut, fullOut := filepath.Join(t.TempDir(), "inc"), filepath.Join(t.TempDir(), "full")
		code, _, stderr := execCLI(t, cacheDir, "", "build", "--timing", "-o", incOut, projDir)
		if code != 0 || !strings.Contains(stderr, "-inc, 1/5 files") {
			t.Fatalf("after editing %s: expected incremental build of 1/5 files, got code=%d err=%q", name, code, stderr)
		}
		if code, _, stderr := execCLI(t, refCacheDir, "", "build", "--no-cache", "-o", fullOut, projDir); code != 0 {
			t.Fatalf("reference full build: %s", stderr)
		}
		assertSameFiles(t, fullOut, incOut)
		code, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
		if code != 0 || strings.TrimSpace(stdout) != "codec for Point Point[x=1, y=2]" {
			t.Fatalf("after editing %s: run code=%d out=%q err=%q", name, code, stdout, stderr)
		}
	}
}

// AutoService-style processors merge their services file with the one already in CLASS_OUTPUT.
func TestIncrementalMergingProcessorSeesEarlierOutput(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildSvcProcessor(t, jdk, "Service", "CLASS", "ServiceProcessor", `package com.inc.svc;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.tools.*;

@SupportedAnnotationTypes("com.inc.svc.Service")
public final class ServiceProcessor extends AbstractProcessor {
    private static final String PATH = "META-INF/services/com.inc.svc.Codec";
    private final Set<String> seen = new TreeSet<>();
    @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        for (Element el : roundEnv.getElementsAnnotatedWith(Service.class)) seen.add(((TypeElement) el).getQualifiedName().toString());
        if (!roundEnv.processingOver() || seen.isEmpty()) return true;
        Set<String> all = new TreeSet<>();
        try (BufferedReader reader = new BufferedReader(processingEnv.getFiler().getResource(StandardLocation.CLASS_OUTPUT, "", PATH).openReader(true))) {
            reader.lines().filter(line -> !line.isBlank()).forEach(all::add);
        } catch (IOException e) {
            // No earlier services file.
        }
        if (!all.addAll(seen)) return true;
        try (Writer w = processingEnv.getFiler().createResource(StandardLocation.CLASS_OUTPUT, "", PATH).openWriter()) {
            for (String name : all) w.write(name + "\n");
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        return true;
    }
}
`)

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.svc.Codec;
import java.util.*;
public class Main {
    public static void main(String[] args) {
        List<String> names = new ArrayList<>();
        for (Codec codec : ServiceLoader.load(Codec.class)) names.add(codec.describe());
        Collections.sort(names);
        System.out.println(String.join(",", names));
    }
}
`)
	codecAPath := writeJavaFile(t, projDir, "src/main/app/CodecA.java", `package app;
@com.inc.svc.Service
public class CodecA implements com.inc.svc.Codec { public String describe() { return "A1"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/CodecB.java", `package app;
@com.inc.svc.Service
public class CodecB implements com.inc.svc.Codec { public String describe() { return "B1"; } }
`)
	for _, className := range []string{"F1", "F2"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(codecAPath, []byte(`package app;
@com.inc.svc.Service
public class CodecA implements com.inc.svc.Codec { public String describe() { return "A2"; } }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after body edit: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1 file, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}
	services, err := os.ReadFile(filepath.Join(result.ClassesDir, "META-INF/services/com.inc.svc.Codec"))
	if err != nil || string(services) != "app.CodecA\napp.CodecB\n" {
		t.Fatalf("services file should list both codecs: %q, %v", services, err)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, inputs)
	if got := runJava(t, jdk, "-cp", result.ClassesDir+string(os.PathListSeparator)+apiJar, "app.Main"); got != "A2,B1" {
		t.Fatalf("unexpected output %q", got)
	}
}

// A processor that rebuilds an aggregate from the types it sees in one compilation would drop the
// types of clean sources, so the build falls back to a full compile.
func TestIncrementalAggregatingProcessorFallsBack(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildSvcProcessor(t, jdk, "Registered", "CLASS", "RegistryProcessor", `package com.inc.svc;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;

@SupportedAnnotationTypes("com.inc.svc.Registered")
public final class RegistryProcessor extends AbstractProcessor {
    private boolean written;
    @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        List<String> names = new ArrayList<>();
        for (Element el : roundEnv.getElementsAnnotatedWith(Registered.class)) names.add(el.getSimpleName().toString());
        if (written || names.isEmpty()) return true;
        Collections.sort(names);
        try (Writer w = processingEnv.getFiler().createSourceFile("app.Registry").openWriter()) {
            w.write("package app; public final class Registry { public static String names() { return \"" + String.join(",", names) + "\"; } }\n");
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        written = true;
        return true;
    }
}
`)

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(Registry.names() + ":" + new Alpha().v()); }
}
`)
	alphaPath := writeJavaFile(t, projDir, "src/main/app/Alpha.java", "package app;\n@com.inc.svc.Registered\npublic class Alpha { public int v() { return 1; } }\n")
	writeJavaFile(t, projDir, "src/main/app/Beta.java", "package app;\n@com.inc.svc.Registered\npublic class Beta {}\n")
	for _, className := range []string{"F1", "F2"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(alphaPath, []byte("package app;\n@com.inc.svc.Registered\npublic class Alpha { public int v() { return 2; } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after body edit: %v", err)
	}
	if result.Incremental {
		t.Fatalf("expected a full compile when the processor rewrites its aggregate, got incremental compile of %d/%d", result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, inputs)
	if got := runJava(t, jdk, "-cp", result.ClassesDir+string(os.PathListSeparator)+apiJar, "app.Main"); got != "Alpha,Beta:2" {
		t.Fatalf("unexpected output %q", got)
	}
}

// The edited source uses clean classes of its own module, from its package and from another one.
func TestIncrementalKeepsModuleInfo(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/module-info.java", "module app { exports app; }\n")
	mainSource := `package app;
public class Main {
    public static void main(String[] args) { System.out.println(Main.class.getModule().getName() + " " + Helper.v() + " " + app.util.U.w() + "%s"); }
}
`
	mainPath := writeJavaFile(t, projDir, "src/main/app/Main.java", fmt.Sprintf(mainSource, ""))
	writeJavaFile(t, projDir, "src/main/app/Helper.java", "package app;\npublic class Helper { public static String v() { return \"one\"; } }\n")
	writeJavaFile(t, projDir, "src/main/app/util/U.java", "package app.util;\npublic class U { public static String w() { return \"u\"; } }\n")
	writeJavaFile(t, projDir, "src/main/app/Other.java", "package app;\npublic class Other {}\n")
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(mainPath, []byte(fmt.Sprintf(mainSource, "!")), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{})
	if err != nil {
		t.Fatalf("compile after body edit: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1 file, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, BuildInputs{})
	if got := runJava(t, jdk, "-p", result.ClassesDir, "-m", "app/app.Main"); got != "app one u!" {
		t.Fatalf("unexpected output %q", got)
	}
}

// Removing a nested class must recompile its users so the build reports the error a full build would.
func TestIncrementalRemovedClassRecompilesUsers(t *testing.T) {
	jdk, cacheDir, _ := newIncrementalCaches(t)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(Outer.Inner.v()); }
}
`)
	outerPath := writeJavaFile(t, projDir, "src/main/app/Outer.java", "package app;\npublic class Outer { public static class Inner { public static String v() { return \"in\"; } } }\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(outerPath, []byte("package app;\npublic class Outer {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err == nil || !strings.Contains(err.Error(), "Main.java") {
		t.Fatalf("expected a compile error in Main.java after removing Outer.Inner, got %v", err)
	}
}

// The previous output still holds a removed class, so a source that keeps using it must not compile
// against that stale copy, even when no other source depends on it.
func TestIncrementalRemovedClassStillUsedByItsSource(t *testing.T) {
	jdk, cacheDir, _ := newIncrementalCaches(t)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println("main"); }
}
`)
	ownerPath := writeJavaFile(t, projDir, "src/main/app/Owner.java", "package app;\npublic class Owner { public static String v() { return Helper.v(); } }\nclass Helper { static String v() { return \"h\"; } }\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(ownerPath, []byte("package app;\npublic class Owner { public static String v() { return Helper.v(); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err == nil || !strings.Contains(err.Error(), "Helper") {
		t.Fatalf("expected a compile error for the removed Helper class, got %v", err)
	}
}

// A dirty source that declares a class a clean source already declares must report the duplicate.
func TestIncrementalDuplicateClassAcrossFilesFails(t *testing.T) {
	jdk, cacheDir, _ := newIncrementalCaches(t)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", "package app;\npublic class Main { public static void main(String[] args) { System.out.println(Shared.v()); } }\n")
	writeJavaFile(t, projDir, "src/main/app/First.java", "package app;\npublic class First {}\nclass Shared { static String v() { return \"first\"; } }\n")
	secondPath := writeJavaFile(t, projDir, "src/main/app/Second.java", "package app;\npublic class Second {}\n")
	for _, className := range []string{"F1", "F2"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(secondPath, []byte("package app;\npublic class Second {}\nclass Shared { static String v() { return \"second\"; } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, BuildInputs{}); err == nil || !strings.Contains(err.Error(), "duplicate class") {
		t.Fatalf("expected a duplicate class error, got %v", err)
	}
}

// buildGenForProcessor builds a processor for the SOURCE-retention @GenFor(Type.class): it
// generates <Type>Info, whose describe(Type) calls every record accessor of Type, and an
// avaje-inject-style top-level <Type>$DI that delegates to it.
func buildGenForProcessor(t *testing.T, jdk JDK) (BuildInputs, string) {
	t.Helper()
	return buildSvcProcessor(t, jdk, "GenFor", "SOURCE", "GenForProcessor", `package com.inc.svc;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.lang.model.type.*;

@SupportedAnnotationTypes("com.inc.svc.GenFor")
public final class GenForProcessor extends AbstractProcessor {
    @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        for (Element el : roundEnv.getElementsAnnotatedWith(GenFor.class)) {
            List<? extends TypeMirror> types = List.of();
            try { el.getAnnotation(GenFor.class).value(); } catch (MirroredTypesException e) { types = e.getTypeMirrors(); }
            for (TypeMirror type : types) {
                TypeElement target = (TypeElement) processingEnv.getTypeUtils().asElement(type);
                String pkg = processingEnv.getElementUtils().getPackageOf(target).getQualifiedName().toString();
                String name = target.getSimpleName() + "Info";
                StringJoiner fields = new StringJoiner(" + \",\" + ");
                for (RecordComponentElement component : target.getRecordComponents()) {
                    fields.add("\"" + component.getSimpleName() + "=\" + value." + component.getSimpleName() + "()");
                }
                String di = target.getSimpleName() + "$DI";
                try (Writer w = processingEnv.getFiler().createSourceFile(pkg + "." + name, el).openWriter();
                     Writer d = processingEnv.getFiler().createSourceFile(pkg + "." + di, el).openWriter()) {
                    w.write("package " + pkg + "; public final class " + name + " { public static String describe(" + target.getSimpleName() + " value) { return " + fields + "; } }\n");
                    d.write("package " + pkg + "; public final class " + di + " { public static String describe(" + target.getSimpleName() + " value) { return " + name + ".describe(value); } }\n");
                } catch (IOException e) {
                    throw new UncheckedIOException(e);
                }
            }
        }
        return true;
    }
}
`)
}

// Like avaje's @Json.Import, a SOURCE-retention annotation on Imports makes the processor generate
// a class from Point's shape, and no class file links Imports to Point. Changing Point's components
// does not recompile Imports, so the generated class would go stale: the build must fall back.
func TestIncrementalRebuildsStaleGeneratedClass(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildGenForProcessor(t, jdk)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(PointInfo.describe(new Point(1, 2))); }
}
`)
	pointPath := writeJavaFile(t, projDir, "src/main/app/Point.java", "package app;\npublic record Point(int x, int y) {}\n")
	writeJavaFile(t, projDir, "src/main/app/Imports.java", "package app;\n@com.inc.svc.GenFor(Point.class)\nfinal class Imports {}\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(pointPath, []byte("package app;\npublic record Point(int x, int y, int z) { public Point(int x, int y) { this(x, y, 3); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after adding a component: %v", err)
	}
	if result.Incremental {
		t.Fatalf("expected a full compile for a stale generated class, got incremental compile of %d/%d", result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, inputs)
	if got := runJava(t, jdk, "-cp", result.ClassesDir+string(os.PathListSeparator)+apiJar, "app.Main"); got != "x=1,y=2,z=3" {
		t.Fatalf("unexpected output %q", got)
	}
}

// Generated classes that reference an ABI-changed type stay incremental when the processor
// regenerated them, here because the annotation sits on the changed type itself. Point$DI is a
// generated top-level class with $ in its name.
func TestIncrementalKeepsRegeneratedClass(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildGenForProcessor(t, jdk)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { Point p = new Point(1, 2); System.out.println(Point$DI.describe(p) + " " + p.x()); }
}
`)
	pointPath := writeJavaFile(t, projDir, "src/main/app/Point.java", "package app;\n@com.inc.svc.GenFor(Point.class)\npublic record Point(int x, int y) {}\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	if err := os.WriteFile(pointPath, []byte("package app;\n@com.inc.svc.GenFor(Point.class)\npublic record Point(int x, int y) { public int sum() { return x + y; } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after adding a method: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 2 {
		t.Fatalf("expected incremental compile of Point and Main, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}
	assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, inputs)
	if got := runJava(t, jdk, "-cp", result.ClassesDir+string(os.PathListSeparator)+apiJar, "app.Main"); got != "x=1,y=2 1" {
		t.Fatalf("unexpected output %q", got)
	}
}

// SOURCE-retention annotations do not reach class files, so changing or removing one in a dirty
// source must fall back: the processor would drop or change output that the stage still holds.
func TestIncrementalSourceAnnotationChangeFallsBack(t *testing.T) {
	jdk, cacheDir, refCacheDir := newIncrementalCaches(t)
	inputs, apiJar := buildGenForProcessor(t, jdk)
	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        StringBuilder out = new StringBuilder();
        for (String name : new String[] {"PointInfo", "OtherInfo"}) {
            try { Class.forName("app." + name); out.append(name).append(' '); } catch (ClassNotFoundException e) { }
        }
        System.out.println(out.toString().trim() + ":" + Imports.tag());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Point.java", "package app;\npublic record Point(int x, int y) {}\n")
	writeJavaFile(t, projDir, "src/main/app/Other.java", "package app;\npublic record Other(String name) {}\n")
	importsPath := writeJavaFile(t, projDir, "src/main/app/Imports.java", "package app;\n@com.inc.svc.GenFor({Point.class, Other.class})\nfinal class Imports { static String tag() { return \"a\"; } }\n")
	for _, className := range []string{"F1", "F2", "F3"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; class "+className+" {}")
	}
	if _, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	steps := []struct {
		name, imports, want string
		incremental         bool
	}{
		{"body edit naming annotations in a string and a comment", "@com.inc.svc.GenFor({Point.class, Other.class})\nfinal class Imports { static String tag() { return \"@GenFor(Other.class)\"; } } // @Deprecated", "PointInfo OtherInfo:@GenFor(Other.class)", true},
		{"argument change", "@com.inc.svc.GenFor(Point.class)\nfinal class Imports { static String tag() { return \"@GenFor(Other.class)\"; } } // @Deprecated", "PointInfo:@GenFor(Other.class)", false},
		{"annotation removed", "final class Imports { static String tag() { return \"@GenFor(Other.class)\"; } } // @Deprecated", ":@GenFor(Other.class)", false},
	}
	for _, step := range steps {
		if err := os.WriteFile(importsPath, []byte("package app;\n"+step.imports+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		result, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
		if err != nil {
			t.Fatalf("%s: compile: %v", step.name, err)
		}
		if result.Incremental != step.incremental || (step.incremental && result.CompiledFiles != 1) {
			t.Fatalf("%s: want incremental=%v, got incremental=%v compiled=%d/%d", step.name, step.incremental, result.Incremental, result.CompiledFiles, result.FileCount)
		}
		assertSameAsFullBuild(t, jdk, refCacheDir, projDir, result.ClassesDir, inputs)
		if got := runJava(t, jdk, "-cp", result.ClassesDir+string(os.PathListSeparator)+apiJar, "app.Main"); got != step.want {
			t.Fatalf("%s: unexpected output %q", step.name, got)
		}
	}
}

func TestHashJavaAnnotations(t *testing.T) {
	same := [][2]string{
		{"@A(x = 1) class C {}", "@A( x=1 )\nclass C { int y; }"},
		{"@A(@B(1)) @C class D {}", "@A( @B( 1 ) )\n@C\nclass D {}"},
		{"@a.b.A(1)", "@a . b. A(1)"},
		{"@A(Long.MAX_VALUE)", "@A(Long . MAX_VALUE)"},
		{"class C { String s = \"@B(\"; char c = '@'; char q = '\\''; /* @B */ // @B\nString t = \"\"\"\n @B(\"x)\")\n\"\"\"; }", "class C {}"},
		{"public @interface A { int value(); }", "public interface A {}"},
		{"@Override public void run() {}", "public void run() {}"},
		{"void f() { @SuppressWarnings({\"unused\", \"@B(1)\"}) int x; @java.lang.Override @C int y; }", "void f() { int x; @C int y; }"},
	}
	for _, pair := range same {
		if hashJavaAnnotations([]byte(pair[0])) != hashJavaAnnotations([]byte(pair[1])) {
			t.Errorf("want the same annotation hash for %q and %q", pair[0], pair[1])
		}
	}
	different := [][2]string{
		{"@A(1)", "@A(2)"},
		{"@A", "@B"},
		{"@A @B", "@B @A"},
		{"@A(x = \"a)\")", "@A(x = \"a\")"},
		{"@A({Point.class, Other.class})", "@A(Point.class)"},
		{"@A(x = 1) class C {}", "class C {}"},
		{"// x\r@B(1) class C {}", "// x\rclass C {}"},
	}
	for _, pair := range different {
		if hashJavaAnnotations([]byte(pair[0])) == hashJavaAnnotations([]byte(pair[1])) {
			t.Errorf("want different annotation hashes for %q and %q", pair[0], pair[1])
		}
	}
}
