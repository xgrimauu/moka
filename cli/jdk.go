package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type JDK struct {
	Home         string
	Java         string
	Javac        string
	Version      string
	MajorVersion int
	Fingerprint  string
}

func detectJDK() (JDK, error) {
	javaPath, javacPath, home, err := locateJDKBinaries()
	if err != nil {
		return JDK{}, err
	}

	realJavac, err := filepath.EvalSymlinks(javacPath)
	if err == nil {
		javacPath = realJavac
	}
	realJava, err := filepath.EvalSymlinks(javaPath)
	if err == nil {
		javaPath = realJava
	}

	version, major, fingerprint := readReleaseFile(home, javacPath)
	if !hasJavaOverride() && !matchesTemurin(version, major) {
		return JDK{}, fmt.Errorf("expected Temurin %s at %s; move the incomplete installation aside", temurinVersion, home)
	}
	if version == "" {
		return JDK{}, fmt.Errorf("cannot read the Java version from %s", filepath.Join(home, "release"))
	}

	return JDK{
		Home:         home,
		Java:         javaPath,
		Javac:        javacPath,
		Version:      version,
		MajorVersion: major,
		Fingerprint:  fingerprint,
	}, nil
}

func hasJavaOverride() bool {
	return strings.TrimSpace(os.Getenv("MOKA_JAVA_HOME")) != ""
}

func locateJDKBinaries() (javaPath, javacPath, home string, err error) {
	home = strings.TrimSpace(os.Getenv("MOKA_JAVA_HOME"))
	if home == "" {
		root, err := managedRoot()
		if err != nil {
			return "", "", "", err
		}
		home = jdkHome(root)
	}
	javaPath, javacPath = filepath.Join(home, "bin", "java"), filepath.Join(home, "bin", "javac")
	if !isExecutableFile(javaPath) || !isExecutableFile(javacPath) {
		return "", "", "", fmt.Errorf("%q does not contain bin/java and bin/javac", home)
	}
	return javaPath, javacPath, home, nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func readReleaseFile(home, javacPath string) (version string, major int, fingerprint string) {
	data, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		return "", 0, ""
	}

	var javaVersion, runtimeVersion, fullVersion string
	for _, line := range strings.Split(string(data), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		value = strings.Trim(value, "\"")
		switch key {
		case "JAVA_VERSION":
			javaVersion = value
		case "JAVA_RUNTIME_VERSION":
			runtimeVersion = value
		case "FULL_VERSION":
			fullVersion = value
		}
	}

	version = cmp.Or(runtimeVersion, fullVersion, javaVersion)
	if version == "" {
		return "", 0, ""
	}

	major = cmp.Or(parseMajorVersion(javaVersion), parseMajorVersion(version))

	hasher := sha256.New()
	hasher.Write([]byte(javacPath))
	hasher.Write([]byte{0})
	hasher.Write(data)
	return version, major, hex.EncodeToString(hasher.Sum(nil))
}

func parseMajorVersion(version string) int {
	version = strings.TrimSpace(version)
	if version == "" {
		return 0
	}
	if strings.HasPrefix(version, "1.") {
		version = strings.TrimPrefix(version, "1.")
	}
	end := 0
	for end < len(version) && version[end] >= '0' && version[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	major, err := strconv.Atoi(version[:end])
	if err != nil {
		return 0
	}
	return major
}
