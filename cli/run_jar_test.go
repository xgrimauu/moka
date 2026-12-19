package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIRunJarWithoutJavaOnPath(t *testing.T) {
	cacheDir := t.TempDir()
	dir := t.TempDir()
	source := writeJavaFile(t, dir, "Echo.java", `import java.lang.management.ManagementFactory;
public class Echo {
    public static void main(String[] args) throws Exception {
        var flags = ManagementFactory.getRuntimeMXBean().getInputArguments();
        System.out.println(flags.contains("--enable-preview") + ":" + System.getProperty("moka.k"));
        System.out.println(String.join(",", args));
        System.in.transferTo(System.out);
        System.exit(42);
    }
}`)
	jar := filepath.Join(dir, "my app.jar")
	if code, _, stderr := execCLI(t, cacheDir, "", "build", source, "-o", jar); code != 0 {
		t.Fatalf("build: code=%d stderr=%q", code, stderr)
	}
	t.Setenv("PATH", t.TempDir())
	code, stdout, stderr := execCLI(t, cacheDir, "input\n", "run", "--timing", "--enable-preview",
		"--jvm-arg", "-Dmoka.k=value", jar, "--help", "two words")
	if code != 42 || stdout != "true:value\n--help,two words\ninput\n" {
		t.Fatalf("run jar: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "moka: run ") || strings.Contains(stderr, "compile") {
		t.Fatalf("unexpected jar timing: %q", stderr)
	}
}

func TestCLIRunDirectoryWithJarSuffix(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "project.jar")
	writeJavaFile(t, dir, "Main.java", `public class Main {
    public static void main(String[] args) { System.out.println("project"); }
}`)
	code, stdout, stderr := execCLI(t, t.TempDir(), "", "run", dir)
	if code != 0 || stdout != "project\n" {
		t.Fatalf("run directory: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
