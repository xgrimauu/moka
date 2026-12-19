package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const temurinVersion = "25.0.5.1+2"

// Eclipse Adoptium release jdk-25.0.5.1+2, JDK HotSpot tar.gz assets.
var temurinSHA = map[string]string{
	"aarch64_mac":   "248353ea41be39d5d2c1c67c7ce0ae4d1668966aacd0c5308464bc1be42f677b",
	"x64_mac":       "b4b96fb7b9babd1b4faab1238e1835d0d7dd77b0690d220643c749a9ac00db36",
	"aarch64_linux": "c37879e0d08eeb1baa69fcbb7758cd455b7b1c0ceab1e2a136ccb1713c530984",
	"x64_linux":     "760f91b22c3efc9bd1b64ff950598231be82928cc807e30691a0e7a2995a62c0",
}

func managedRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".moka", "toolchains", "temurin-"+temurinVersion+"-"+runtime.GOOS+"-"+runtime.GOARCH), nil
}

func jdkHome(root string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(root, "Contents", "Home")
	}
	return root
}

func cmdSetup(args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("setup", stderr)
	offline := flags.Bool("offline", false, "check the selected JDK without downloading")
	if err := flags.Parse(args); err != nil {
		return flagExitCode(flags, stdout, err)
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "moka setup: unexpected arguments")
		return 2
	}
	if !hasJavaOverride() {
		root, err := managedRoot()
		if err == nil {
			err = ensureManagedJDK(root, *offline, stderr)
		}
		if err != nil {
			fmt.Fprintf(stderr, "moka setup: %v\n", err)
			return 1
		}
	}
	_, jdk, err := resolveToolchain()
	if err != nil {
		fmt.Fprintf(stderr, "moka setup: %v\n", err)
		return 1
	}
	if hasJavaOverride() {
		if err := checkLaunchers(jdk.Home); err != nil {
			fmt.Fprintf(stderr, "moka setup: %v\n", err)
			return 1
		}
	}
	printVersion(stdout, jdk)
	return 0
}

func checkLaunchers(home string) error {
	for _, name := range []string{"java", "javac"} {
		tool := filepath.Join(home, "bin", name)
		if output, err := exec.Command(tool, "-version").CombinedOutput(); err != nil {
			return fmt.Errorf("cannot run %s: %w %s", tool, err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

func ensureManagedJDK(root string, offline bool, progress io.Writer) error {
	if _, err := os.Stat(root); err == nil {
		if !validTemurin(root) {
			return fmt.Errorf("incomplete JDK at %s; move it aside and rerun `moka setup`", root)
		}
		return checkLaunchers(jdkHome(root))
	} else if !os.IsNotExist(err) {
		return err
	}
	if offline {
		return fmt.Errorf("JDK not installed; run `moka setup` online")
	}
	arch := map[string]string{"arm64": "aarch64", "amd64": "x64"}[runtime.GOARCH]
	osName := map[string]string{"darwin": "mac", "linux": "linux"}[runtime.GOOS]
	target := arch + "_" + osName
	want, ok := temurinSHA[target]
	if !ok {
		return fmt.Errorf("no managed JDK for %s/%s; set MOKA_JAVA_HOME", runtime.GOOS, runtime.GOARCH)
	}
	url := fmt.Sprintf("https://github.com/adoptium/temurin25-binaries/releases/download/jdk-%s/OpenJDK25U-jdk_%s_hotspot_%s.tar.gz",
		strings.ReplaceAll(temurinVersion, "+", "%2B"), target, strings.ReplaceAll(temurinVersion, "+", "_"))
	fmt.Fprintf(progress, "Downloading Temurin %s for %s/%s (120–142 MB, once)...\n", temurinVersion, runtime.GOOS, runtime.GOARCH)
	return installJDK(root, url, want)
}

func validTemurin(root string) bool {
	home := jdkHome(root)
	java, javac := filepath.Join(home, "bin", "java"), filepath.Join(home, "bin", "javac")
	version, major, _ := readReleaseFile(home, javac)
	return matchesTemurin(version, major) && isExecutableFile(java) && isExecutableFile(javac)
}

func matchesTemurin(version string, major int) bool {
	return major == requiredJDK && strings.TrimSuffix(version, "-LTS") == temurinVersion
}

func installJDK(root, url, want string) error {
	parent := filepath.Dir(root)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archive := filepath.Join(stage, "jdk.tar.gz")
	if err := downloadJDK(archive, url, want); err != nil {
		return err
	}
	image := filepath.Join(stage, "image")
	if err := os.Mkdir(image, 0o755); err != nil {
		return err
	}
	if out, err := exec.Command("tar", "-xzf", archive, "-C", image, "--strip-components=1").CombinedOutput(); err != nil {
		return fmt.Errorf("extract JDK: %w: %s", err, out)
	}
	if !validTemurin(image) {
		return fmt.Errorf("archive does not contain Temurin %s", temurinVersion)
	}
	if err := checkLaunchers(jdkHome(image)); err != nil {
		return err
	}
	// A concurrent installer may already have published this exact version.
	if err := os.Rename(image, root); err != nil && !validTemurin(root) {
		return err
	}
	return nil
}

func downloadJDK(archive, url, want string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download JDK: %s", response.Status)
	}
	file, err := os.Create(archive)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(file, hash), response.Body)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != want {
		return fmt.Errorf("JDK SHA-256 mismatch; refusing to extract")
	}
	return nil
}
