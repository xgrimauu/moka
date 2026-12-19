package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ideaFile(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".idea", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(raw, &struct{}{}); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, raw)
	}
	return string(raw)
}

func TestIDEProjectAndRefresh(t *testing.T) {
	dir, cache := t.TempDir(), t.TempDir()
	t.Chdir(dir)
	run := func(args ...string) {
		t.Helper()
		if code, _, stderr := execCLI(t, cache, "", args...); code != 0 || stderr != "" {
			t.Fatalf("%v: code %d, %s", args, code, stderr)
		}
	}
	run("init", "--org", "com.example", "--java", "21")
	run("sync")
	if isExistingDir(".idea") {
		t.Fatal("sync opted a project into IDE generation")
	}
	run("ide")
	original, err := os.Stat(".idea/moka.iml")
	if err != nil {
		t.Fatal(err)
	}
	run("ide", ".")
	if after, err := os.Stat(".idea/moka.iml"); err != nil || !os.SameFile(original, after) {
		t.Fatal("unchanged .iml was rewritten")
	}
	if !strings.Contains(ideaFile(t, dir, "modules.xml"), "$PROJECT_DIR$/.idea/moka.iml") ||
		!strings.Contains(ideaFile(t, dir, "misc.xml"), `project-jdk-name="25"`) {
		t.Fatal("missing module or JDK")
	}
	writeJavaFile(t, dir, ".idea/misc.xml", `<project version="4"><component name="custom" /></project>`)
	for _, file := range []string{"a & b.jar", "test.jar", "processor.jar"} {
		writeJavaFile(t, dir, file, "PK\x05\x06"+strings.Repeat("\x00", 18))
	}
	run("add", "--name", "lib", "./a & b.jar")
	run("add", "--test", "./test.jar")
	run("add", "--processor", "./processor.jar")
	module := ideaFile(t, dir, "moka.iml")
	for _, part := range []string{`LANGUAGE_LEVEL="JDK_21"`, "/src/main\"", "/src/test\" isTestSource=\"true\"",
		`type="java-resource"`, `type="java-test-resource"`, `scope="TEST"`, `scope="COMPILE"`, "a &amp; b.jar!/", "test.jar!/"} {
		if !strings.Contains(module, part) {
			t.Fatalf("missing %s in %s", part, module)
		}
	}
	if strings.Contains(module, "packagePrefix") || strings.Contains(module, "processor.jar") ||
		strings.Index(module, "test.jar") > strings.Index(module, `scope="COMPILE"`) {
		t.Fatalf("incorrect source prefix or scope: %s", module)
	}
	compiler := ideaFile(t, dir, "compiler.xml")
	if !strings.Contains(compiler, `target="21"`) || !strings.Contains(compiler, `useClasspath="false"`) ||
		!strings.Contains(compiler, "processor.jar") {
		t.Fatalf("unexpected compiler settings: %s", compiler)
	}
	writeJavaFile(t, dir, "moka.toml", "java = 25\n")
	run("sync")
	if strings.Contains(ideaFile(t, dir, "moka.iml"), ".jar!/") ||
		strings.Contains(ideaFile(t, dir, "compiler.xml"), "processor.jar") ||
		!strings.Contains(ideaFile(t, dir, "misc.xml"), "custom") {
		t.Fatal("refresh left stale dependencies or replaced the user SDK")
	}
}

func TestIDESourceDependencies(t *testing.T) {
	root, cache := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "app")
	writeJavaFile(t, dir, "moka.toml", "[dependencies]\nlib = \"../lib\"\n")
	writeJavaFile(t, dir, "src/main/api/Main.java", "package org.demo.api; class Main {}")
	writeJavaFile(t, root, "lib/src/main/lib/Lib.java", "package lib; public class Lib {}")
	writeJavaFile(t, root, "lib/src/main/resources/data", "abc")
	if code, _, stderr := execCLI(t, cache, "", "ide", dir); code != 0 {
		t.Fatal(stderr)
	}
	module := ideaFile(t, dir, "moka.iml")
	for _, part := range []string{`packagePrefix="org.demo"`, "/lib/src/main\"", "/lib/src/main/resources\"", "/classes\""} {
		if !strings.Contains(module, part) {
			t.Fatalf("missing %s in %s", part, module)
		}
	}
}

func TestIDEProtectsExistingSettings(t *testing.T) {
	dir, cache := t.TempDir(), t.TempDir()
	writeJavaFile(t, dir, "moka.toml", "java = 25\n")
	foreign := writeJavaFile(t, dir, ".idea/compiler.xml", "<project />")
	if code, _, stderr := execCLI(t, cache, "", "ide", dir); code != 1 || !strings.Contains(stderr, "preserving") {
		t.Fatalf("expected conflict: %d %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, ".idea/modules.xml")); !os.IsNotExist(err) {
		t.Fatal("wrote part of a conflicting project")
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := execCLI(t, cache, "", "ide", dir); code != 0 {
		t.Fatal(stderr)
	}
	edited := strings.Replace(ideaFile(t, dir, "moka.iml"), "JDK_25", "JDK_21", 1)
	writeJavaFile(t, dir, ".idea/moka.iml", edited)
	if code, _, _ := execCLI(t, cache, "", "ide", dir); code != 1 || ideaFile(t, dir, "moka.iml") != edited {
		t.Fatal("must preserve edits to previously generated files")
	}
}
