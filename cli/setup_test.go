package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedSetup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MOKA_CACHE_DIR", t.TempDir())
	t.Setenv("MOKA_JAVA_HOME", "")
	t.Setenv("JAVA_HOME", t.TempDir())
	root, err := managedRoot()
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := runCLI([]string{"setup", "--offline"}, nil, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "online") {
		t.Fatalf("missing JDK: %d, %s", code, &stderr)
	}
	if _, err := os.Stat(filepath.Dir(root)); !os.IsNotExist(err) {
		t.Fatalf("offline setup created a toolchain directory: %v", err)
	}

	fixture := t.TempDir()
	home := jdkHome(filepath.Join(fixture, "jdk"))
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"java", "javac"} {
		if err := os.WriteFile(filepath.Join(home, "bin", tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "release"), []byte(`JAVA_VERSION="`+temurinVersion+`-LTS"`), 0o644); err != nil {
		t.Fatal(err)
	}
	archive, err := exec.Command("tar", "-czf", "-", "-C", fixture, "jdk").Output()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(archive)
	}))
	defer server.Close()
	if err := installJDK(root, server.URL, "bad"); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("invalid digest: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(root)); err != nil || len(entries) != 0 {
		t.Fatalf("bad download left files: %v, %v", entries, err)
	}
	if err := installJDK(root, server.URL, fmt.Sprintf("%x", sha256.Sum256(archive))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{{"setup", "--offline"}, {"setup"}, {"version"}} {
		out.Reset()
		stderr.Reset()
		if code := runCLI(args, nil, &out, &stderr); code != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), jdkHome(root)+", managed") {
			t.Fatalf("%v: %d, %s, %s", args, code, &out, &stderr)
		}
	}
	if err := os.WriteFile(filepath.Join(jdkHome(root), "bin", "javac"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := runCLI([]string{"setup", "--offline"}, nil, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "cannot run") {
		t.Fatalf("broken launcher: %d, %s", code, &stderr)
	}
	if err := os.WriteFile(filepath.Join(jdkHome(root), "release"), []byte(`JAVA_VERSION="25.0.1"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := detectJDK(); err == nil || !strings.Contains(err.Error(), temurinVersion) {
		t.Fatalf("wrong managed version accepted: %v", err)
	}
	stderr.Reset()
	t.Setenv("MOKA_JAVA_HOME", home)
	out.Reset()
	if code := runCLI([]string{"setup"}, nil, &out, &stderr); code != 0 || !strings.Contains(out.String(), home+", MOKA_JAVA_HOME") {
		t.Fatalf("override: %d, %s, %s", code, &out, &stderr)
	}
	t.Setenv("MOKA_JAVA_HOME", t.TempDir())
	if code := runCLI([]string{"setup"}, nil, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "MOKA_JAVA_HOME") {
		t.Fatalf("invalid override: %d, %s", code, &stderr)
	}
}
