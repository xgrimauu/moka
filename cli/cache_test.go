package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildRepairsDamagedCache(t *testing.T) {
	for _, damage := range []string{"missing", "same size", "extra file", "invalid metadata"} {
		t.Run(damage, func(t *testing.T) { checkCacheRepair(t, damage) })
	}
}

func checkCacheRepair(t *testing.T, damage string) {
	dir, cache := t.TempDir(), t.TempDir()
	writeJavaFile(t, dir, "src/main/Hello.java", `public class Hello {
    public static void main(String[] args) { System.out.println("hello"); }
}`)
	jar := filepath.Join(dir, "hello.jar")
	build := func(t *testing.T) []byte {
		t.Helper()
		if code, _, stderr := execCLI(t, cache, "", "build", "-o", jar, dir); code != 0 {
			t.Fatalf("build: %s", stderr)
		}
		data, err := os.ReadFile(jar)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	want := build(t)
	matches, err := filepath.Glob(filepath.Join(cache, "builds", "*", "classes", "Hello.class"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one cached Hello.class: %v %v", matches, err)
	}
	class := matches[0]
	original, err := os.ReadFile(class)
	if err != nil {
		t.Fatal(err)
	}
	switch damage {
	case "missing":
		err = os.Remove(class)
	case "same size":
		err = os.WriteFile(class, bytes.Replace(original, []byte("hello"), []byte("wrong"), 1), 0o644)
	case "extra file":
		err = os.WriteFile(filepath.Join(filepath.Dir(class), "stale.txt"), []byte("stale"), 0o644)
	case "invalid metadata":
		err = os.WriteFile(filepath.Join(filepath.Dir(class), "..", "meta.json"), []byte("{"), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := build(t); !bytes.Equal(got, want) {
		t.Error("rebuild used damaged cached outputs")
	}
	if code, out, stderr := execCLI(t, cache, "", "run", jar); code != 0 || strings.TrimSpace(out) != "hello" {
		t.Errorf("rebuilt jar: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if code, _, stderr := execCLI(t, cache, "", "build", "--timing", "-o", jar, dir); code != 0 || !strings.Contains(stderr, "(cached)") {
		t.Errorf("repaired entry was not reused: %d %s", code, stderr)
	}
}

func TestComputeBuildKeySensitivity(t *testing.T) {
	jdk21 := JDK{Fingerprint: "jdk-21"}
	jdk25 := JDK{Fingerprint: "jdk-25"}
	sourceBytes := []byte("public class Hello {}")

	baseKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{})
	diffSourceKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: []byte("public class Hello { int x; }")}}, CompileOptions{})
	diffNameKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Other.java", Bytes: sourceBytes}}, CompileOptions{})
	diffReleaseKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{Release: "17"})
	diffPreviewKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{EnablePreview: true})
	diffJDKKey := computeBuildKey(jdk25, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{})
	multiFileKey := computeBuildKey(jdk21, []sourceFile{
		{RelPath: "a/A.java", Bytes: sourceBytes},
		{RelPath: "b/B.java", Bytes: sourceBytes},
	}, CompileOptions{})

	keys := map[string]string{
		"base":    baseKey,
		"src":     diffSourceKey,
		"name":    diffNameKey,
		"release": diffReleaseKey,
		"preview": diffPreviewKey,
		"jdk":     diffJDKKey,
		"multi":   multiFileKey,
	}
	seen := make(map[string]string)
	for label, buildKey := range keys {
		if prevLabel, exists := seen[buildKey]; exists {
			t.Fatalf("cache key collision between %s and %s: %s", prevLabel, label, buildKey)
		}
		seen[buildKey] = label
	}
}

func TestCacheCommitLoadOverwriteAndCorruption(t *testing.T) {
	cacheDir := t.TempDir()
	entryDir := buildCacheEntryDir(cacheDir, "testkey")

	makeTempEntry := func(marker string) string {
		tempDir, err := os.MkdirTemp(cacheDir, "tmp-*")
		if err != nil {
			t.Fatal(err)
		}
		classesDir := filepath.Join(tempDir, "classes")
		if err := os.MkdirAll(classesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(classesDir, "Hello.class"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
		return tempDir
	}

	meta := CacheMeta{
		SourceName:  "Hello.java",
		MainClasses: []MainCandidate{{ClassName: "Hello", SimpleName: "Hello", Rank: 4}},
	}
	if err := commitCacheEntry(cacheDir, makeTempEntry("v1"), entryDir, meta, false); err != nil {
		t.Fatalf("commit v1: %v", err)
	}

	loadedMeta, classesDir, ok := loadCacheEntry(entryDir, nil)
	if !ok {
		t.Fatal("expected cache hit after commit")
	}
	if len(loadedMeta.MainClasses) != 1 || loadedMeta.MainClasses[0].ClassName != "Hello" {
		t.Fatalf("unexpected loaded metadata: %+v", loadedMeta)
	}
	classBytes, err := os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if err != nil || string(classBytes) != "v1" {
		t.Fatalf("expected v1 class bytes, got %q (err=%v)", classBytes, err)
	}

	// Non-overwrite commit when entry already exists keeps existing entry cleanly.
	if err := commitCacheEntry(cacheDir, makeTempEntry("v2-ignored"), entryDir, meta, false); err != nil {
		t.Fatalf("non-overwrite commit should succeed: %v", err)
	}
	classBytes, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(classBytes) != "v1" {
		t.Fatalf("expected v1 preserved, got %q", classBytes)
	}

	// Overwrite commit replaces entry atomically.
	if err := os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := commitCacheEntry(cacheDir, makeTempEntry("v2"), entryDir, meta, true); err != nil {
		t.Fatalf("overwrite commit: %v", err)
	}
	classBytes, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(classBytes) != "v2" {
		t.Fatalf("expected v2 after overwrite, got %q", classBytes)
	}

	// A damaged ABI could otherwise point downstream compilations at stale tests.
	metaPath := filepath.Join(entryDir, "meta.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, append(raw[:len(raw)-1], `,"abi":"wrong"}`...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadCacheEntry(entryDir, nil); ok {
		t.Fatal("expected cache miss on corrupted ABI")
	}

	// Corrupted meta.json is treated as cache miss.
	if err := os.WriteFile(filepath.Join(entryDir, "meta.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadCacheEntry(entryDir, nil); ok {
		t.Fatal("expected cache miss on corrupted meta.json")
	}
}
