package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type LintDiagnostic struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Column   int    `json:"column,omitempty"`
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	Message  string `json:"message"`
}

type LintOptions struct {
	File          string
	Release       string
	EnablePreview bool
	NoDaemon      bool
}

type LintResult struct {
	Diagnostics []LintDiagnostic
	Manifest    *Manifest
	FileCount   int
	UsedWorker  bool
	Duration    time.Duration
}

var builtinWorkerLintRules = []string{
	"unused-import",
	"wildcard-import",
}

func runLint(jdk JDK, cacheDir, projectDir string, options LintOptions) (LintResult, error) {
	start := time.Now()

	var targetFileAbs string
	var manifest *Manifest
	var resolvedDir string
	var mainLabel string
	var mainSources, testSources []sourceFile
	var mainFiles []string

	if options.File != "" {
		fileInfo, err := os.Stat(options.File)
		if err != nil {
			return LintResult{}, err
		}
		if fileInfo.IsDir() {
			return LintResult{}, fmt.Errorf("%s is a directory; pass a single .java file to --file", options.File)
		}
		if !strings.HasSuffix(options.File, ".java") {
			return LintResult{}, fmt.Errorf("%s is not a .java file", options.File)
		}
		absFile, err := filepath.Abs(options.File)
		if err != nil {
			return LintResult{}, err
		}
		targetFileAbs = absFile

		resolvedDir, manifest = findEnclosingProject(absFile, projectDir)
		if resolvedDir != "" {
			mainSources, mainLabel, _, _ = collectMainSourcesIfPresent(resolvedDir)
			if containsSourceAbs(mainSources, absFile) {
				mainFiles = sourcePaths(mainSources)
			} else if testSources, _, _ = collectTestSources(resolvedDir); !containsSourceAbs(testSources, absFile) {
				testSources = nil
			}
		}
		if len(mainFiles) == 0 && len(testSources) == 0 {
			mainFiles = []string{absFile}
		}
	} else {
		absDir, err := filepath.Abs(projectDir)
		if err != nil {
			return LintResult{}, err
		}
		resolvedDir = absDir
		loadedManifest, hasManifest, err := loadManifest(absDir)
		if err != nil {
			return LintResult{}, err
		}
		if hasManifest {
			manifest = loadedManifest
		}
		if mainSources, mainLabel, _, err = collectMainSourcesIfPresent(absDir); err != nil {
			return LintResult{}, err
		}
		if testSources, _, err = collectTestSources(absDir); err != nil {
			return LintResult{}, err
		}
		if len(mainSources) == 0 && len(testSources) == 0 {
			return LintResult{}, fmt.Errorf("no .java files found in %s", absDir)
		}
		mainFiles = sourcePaths(mainSources)
	}

	compileOptions := CompileOptions{
		Release:       options.Release,
		EnablePreview: options.EnablePreview,
		NoDaemon:      options.NoDaemon,
	}
	if compileOptions.Release == "" {
		compileOptions.Release = manifest.javacRelease()
	}
	if compileOptions.EnablePreview && compileOptions.Release == "" && jdk.MajorVersion > 0 {
		compileOptions.Release = strconv.Itoa(jdk.MajorVersion)
	}

	var deps ResolvedDeps
	if manifest != nil && resolvedDir != "" {
		var err error
		deps, err = resolveProjectDeps(jdk, cacheDir, resolvedDir, manifest, compileOptions, false)
		if err != nil {
			return LintResult{}, err
		}
	}

	xlintFlag := buildXLintFlag(manifest)
	activeRules := activeWorkerLintRules(manifest)
	var socketPath string
	if !options.NoDaemon {
		socketPath, _ = ensureDaemonRunning(jdk, cacheDir)
	}
	usedWorker := socketPath != ""
	var stdioMutex sync.Mutex
	var stdioWorker *StdioWorker
	defer func() {
		if stdioWorker != nil {
			stdioWorker.Close()
		}
	}()
	lintFiles := func(classpath, files []string) ([]LintDiagnostic, error) {
		var outDir, generatedDir string
		processorPaths := deps.ProcessorPaths()
		if len(processorPaths) > 0 {
			tempRoot := filepath.Join(cacheDir, "tmp")
			if err := os.MkdirAll(tempRoot, 0o755); err != nil {
				return nil, err
			}
			tempDir, err := os.MkdirTemp(tempRoot, "lint-*")
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(tempDir)
			generatedDir = filepath.Join(tempDir, "generated")
			if err := os.MkdirAll(generatedDir, 0o755); err != nil {
				return nil, err
			}
			outDir = tempDir
		}
		javacOptions := buildJavacOptions(outDir, classpath, processorPaths, generatedDir, compileOptions.Release, options.EnablePreview, xlintFlag)

		request := encodeLintRequest(javacOptions, activeRules, files)
		var response workerResponse
		answered := false
		if socketPath != "" {
			if responseLine, err := sendWorkerLine(socketPath, request, 60*time.Second); err == nil {
				if response, err = decodeCompileResponse(responseLine); err != nil {
					return nil, err
				}
				answered = true
			}
		}
		if !answered {
			stdioMutex.Lock()
			defer stdioMutex.Unlock()
			usedWorker = false
			var err error
			if stdioWorker == nil {
				if stdioWorker, err = startStdioWorker(jdk, cacheDir); err != nil {
					return nil, err
				}
			}
			if response, err = stdioWorker.sendRequest(request); err != nil {
				return nil, err
			}
		}

		var diagnostics []LintDiagnostic
		if err := json.Unmarshal([]byte(response.Diagnostics), &diagnostics); err != nil {
			if !response.OK && strings.TrimSpace(response.Diagnostics) != "" {
				return nil, errors.New(strings.TrimSpace(response.Diagnostics))
			}
			return nil, fmt.Errorf("decode worker lint diagnostics: %w", err)
		}
		if !response.OK && len(diagnostics) == 0 {
			return nil, errors.New("javac lint failed")
		}
		return diagnostics, nil
	}

	isCompileError := func(diagnostic LintDiagnostic) bool {
		return diagnostic.Rule == "compile" && diagnostic.Severity == "error"
	}
	testFiles := sourcePaths(testSources)
	fileCount := len(mainFiles) + len(testFiles)
	var testClasspath []string
	var mainCompileErr *CompileError
	onlyCompileErrors := false
	if len(testFiles) > 0 && len(mainSources) > 0 {
		mainResult, err := compileSourcesWithInputs(jdk, cacheDir, mainLabel, mainSources, compileOptions, deps.BuildInputs(), true)
		if errors.As(err, &mainCompileErr) {
			if len(mainFiles) == 0 {
				mainFiles = sourcePaths(mainSources)
				targetFileAbs = ""
				onlyCompileErrors = true
			}
			testFiles = nil
		} else if err != nil {
			return LintResult{}, err
		} else {
			testClasspath = append(testClasspath, mainResult.ClassesDir)
		}
	}

	var passes sync.WaitGroup
	var testDiagnostics []LintDiagnostic
	var testErr error
	if len(testFiles) > 0 {
		testClasspath = append(testClasspath, deps.TestClasspaths()...)
		testClasspath = append(testClasspath, deps.Classpaths()...)
		passes.Add(1)
		go func() {
			defer passes.Done()
			testDiagnostics, testErr = lintFiles(testClasspath, testFiles)
		}()
	}
	var diagnostics []LintDiagnostic
	var mainErr error
	if len(mainFiles) > 0 {
		diagnostics, mainErr = lintFiles(deps.Classpaths(), mainFiles)
	}
	passes.Wait()
	if err := errors.Join(mainErr, testErr); err != nil {
		return LintResult{}, err
	}
	if onlyCompileErrors {
		diagnostics = slices.DeleteFunc(diagnostics, func(diagnostic LintDiagnostic) bool {
			return !isCompileError(diagnostic)
		})
	}
	if mainCompileErr != nil && !slices.ContainsFunc(diagnostics, isCompileError) {
		return LintResult{}, mainCompileErr
	}
	diagnostics = append(diagnostics, testDiagnostics...)

	if targetFileAbs != "" {
		diagnostics = filterDiagnosticsForFile(diagnostics, targetFileAbs)
	}
	diagnostics = applyLintLevels(diagnostics, manifest)
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].File != diagnostics[j].File {
			return diagnostics[i].File < diagnostics[j].File
		}
		if diagnostics[i].Line != diagnostics[j].Line {
			return diagnostics[i].Line < diagnostics[j].Line
		}
		if diagnostics[i].Column != diagnostics[j].Column {
			return diagnostics[i].Column < diagnostics[j].Column
		}
		return diagnostics[i].Rule < diagnostics[j].Rule
	})

	return LintResult{
		Diagnostics: diagnostics,
		Manifest:    manifest,
		FileCount:   fileCount,
		UsedWorker:  usedWorker,
		Duration:    time.Since(start),
	}, nil
}

func sourcePaths(sources []sourceFile) []string {
	paths := make([]string, len(sources))
	for i, source := range sources {
		paths[i] = source.AbsPath
	}
	return paths
}

func buildXLintFlag(manifest *Manifest) string {
	parts := []string{"all", "-processing"}
	if manifest != nil && len(manifest.Lint) > 0 {
		for _, rule := range slices.Sorted(maps.Keys(manifest.Lint)) {
			level, _ := manifestLintLevel(manifest, rule)
			if level == "off" && !slices.Contains(builtinWorkerLintRules, rule) {
				parts = append(parts, "-"+strings.TrimPrefix(rule, "-"))
			}
		}
	}
	return "-Xlint:" + strings.Join(parts, ",")
}

func activeWorkerLintRules(manifest *Manifest) []string {
	var active []string
	for _, rule := range builtinWorkerLintRules {
		if !isLintRuleDisabled(manifest, rule) {
			active = append(active, rule)
		}
	}
	return active
}

func isLintRuleDisabled(manifest *Manifest, rule string) bool {
	level, configured := manifestLintLevel(manifest, rule)
	return configured && level == "off"
}

func applyLintLevels(diagnostics []LintDiagnostic, manifest *Manifest) []LintDiagnostic {
	if manifest == nil || len(manifest.Lint) == 0 {
		return diagnostics
	}
	filtered := make([]LintDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		if diagnostic.Rule == "compile" {
			filtered = append(filtered, diagnostic)
			continue
		}
		level, configured := manifestLintLevel(manifest, diagnostic.Rule)
		if configured {
			if level == "off" {
				continue
			}
			if level == "warn" {
				diagnostic.Severity = "warning"
			} else if level == "error" {
				diagnostic.Severity = "error"
			}
		}
		filtered = append(filtered, diagnostic)
	}
	return filtered
}

func hasBlockingLintFindings(diagnostics []LintDiagnostic, manifest *Manifest, strict bool) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == "error" || strict {
			return true
		}
		level, configured := manifestLintLevel(manifest, diagnostic.Rule)
		if !configured || level != "warn" {
			return true
		}
	}
	return false
}

func findEnclosingProject(absFile, hintDir string) (string, *Manifest) {
	if hintDir != "" {
		if absHint, err := filepath.Abs(hintDir); err == nil {
			if isPathWithin(absFile, absHint) {
				if manifest, found, err := loadManifest(absHint); err == nil && found {
					return absHint, manifest
				}
			}
		}
	}
	dir := filepath.Dir(absFile)
	for {
		if manifest, found, err := loadManifest(dir); err == nil && found {
			return dir, manifest
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func isPathWithin(path, root string) bool {
	relativePath, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relativePath != ".." && !strings.HasPrefix(relativePath, ".."+string(os.PathSeparator))
}

func containsSourceAbs(sources []sourceFile, absPath string) bool {
	cleanTarget := filepath.Clean(absPath)
	for _, source := range sources {
		if filepath.Clean(source.AbsPath) == cleanTarget {
			return true
		}
	}
	return false
}

func filterDiagnosticsForFile(diagnostics []LintDiagnostic, targetAbs string) []LintDiagnostic {
	targetClean := filepath.Clean(targetAbs)
	resolvedTarget, _ := filepath.EvalSymlinks(targetClean)
	var filtered []LintDiagnostic
	for _, diagnostic := range diagnostics {
		if diagnostic.File == "" {
			filtered = append(filtered, diagnostic)
			continue
		}
		cleanFile := filepath.Clean(diagnostic.File)
		if cleanFile == targetClean {
			filtered = append(filtered, diagnostic)
			continue
		}
		if resolvedTarget != "" {
			if resolvedFile, err := filepath.EvalSymlinks(cleanFile); err == nil && resolvedFile == resolvedTarget {
				filtered = append(filtered, diagnostic)
			}
		}
	}
	return filtered
}

func displayLintPath(file, cwd string) string {
	if file == "" || cwd == "" {
		return file
	}
	if relativePath, err := filepath.Rel(cwd, file); err == nil && !strings.HasPrefix(relativePath, "..") {
		return filepath.ToSlash(relativePath)
	}
	if resolvedCwd, err := filepath.EvalSymlinks(cwd); err == nil {
		if resolvedFile, err := filepath.EvalSymlinks(file); err == nil {
			if relativePath, err := filepath.Rel(resolvedCwd, resolvedFile); err == nil && !strings.HasPrefix(relativePath, "..") {
				return filepath.ToSlash(relativePath)
			}
		}
	}
	return file
}
