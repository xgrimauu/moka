package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type CompileOptions struct {
	Release       string
	EnablePreview bool
	NoCache       bool
	NoDaemon      bool
	KeysOnly      bool
}

type BuildInputs struct {
	Classpath       []string
	ClasspathTokens []string
	ProcessorPath   []string
	ProcessorTokens []string
}

type CompileResult struct {
	BuildKey      string
	ClassesDir    string
	MainClasses   []MainCandidate
	FileCount     int
	CompiledFiles int
	Incremental   bool
	CacheHit      bool
	UsedWorker    bool
	Diagnostics   string
	Duration      time.Duration
}

type CompileError struct {
	Diagnostics string
}

func (compileErr *CompileError) Error() string {
	if strings.TrimSpace(compileErr.Diagnostics) != "" {
		return strings.TrimRight(compileErr.Diagnostics, "\n")
	}
	return "compilation failed"
}

func collectSources(targetPath string) (sources []sourceFile, label string, isDir bool, err error) {
	info, err := os.Stat(targetPath)
	if err != nil {
		return nil, "", false, err
	}

	if !info.IsDir() {
		if !strings.HasSuffix(targetPath, ".java") {
			return nil, "", false, fmt.Errorf("%s is not a .java file", targetPath)
		}
		absTarget, err := filepath.Abs(targetPath)
		if err != nil {
			return nil, "", false, err
		}
		sourceBytes, err := os.ReadFile(absTarget)
		if err != nil {
			return nil, "", false, err
		}
		name := filepath.Base(absTarget)
		return []sourceFile{{AbsPath: absTarget, RelPath: name, Bytes: sourceBytes}}, name, false, nil
	}

	collected, label, hasMain, err := collectMainSourcesIfPresent(targetPath)
	if err != nil {
		return nil, "", true, err
	}
	if !hasMain {
		return nil, "", true, fmt.Errorf("no .java files found in %s", targetPath)
	}
	return collected, label, true, nil
}

func collectMainSourcesIfPresent(projectDir string) ([]sourceFile, string, bool, error) {
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, "", false, err
	}
	label := filepath.Base(absProjectDir)

	scanRoot := absProjectDir
	var skipTopLevel map[string]bool
	var skipExact string
	if standardMainDir := filepath.Join(absProjectDir, "src", "main"); isExistingDir(standardMainDir) {
		scanRoot = standardMainDir
		skipTopLevel = map[string]bool{"resources": true}
	} else {
		skipTopLevel = flatRootSkipDirs()
		skipExact = filepath.Join(absProjectDir, "src", "test")
	}

	collected, err := collectJavaFilesInDir(scanRoot, skipTopLevel, skipExact)
	if err != nil {
		return nil, "", false, err
	}
	if len(collected) == 0 {
		return nil, label, false, nil
	}
	return collected, label, true, nil
}

func collectTestSources(projectDir string) ([]sourceFile, bool, error) {
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, false, err
	}
	testRoot := filepath.Join(absProjectDir, "src", "test")
	if !isExistingDir(testRoot) {
		return nil, false, nil
	}

	collected, err := collectJavaFilesInDir(testRoot, map[string]bool{"resources": true}, "")
	if err != nil {
		return nil, false, err
	}
	if len(collected) == 0 {
		return nil, false, nil
	}
	return collected, true, nil
}

func flatRootSkipDirs() map[string]bool {
	return map[string]bool{
		"build":        true,
		"target":       true,
		"out":          true,
		"node_modules": true,
		"test":         true,
	}
}

func projectResourcesDir(projectDir, scope string) string {
	if !isExistingDir(projectDir) {
		return ""
	}
	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return ""
	}
	resourcesDir := filepath.Join(absDir, "src", scope, "resources")
	if isExistingDir(resourcesDir) {
		return resourcesDir
	}
	return ""
}

func collectJavaFilesInDir(scanRoot string, skipTopLevel map[string]bool, skipExactDir string) ([]sourceFile, error) {
	var collected []sourceFile
	err := filepath.WalkDir(scanRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path == scanRoot {
				return nil
			}
			if skipExactDir != "" && path == skipExactDir {
				return filepath.SkipDir
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == scanRoot && skipTopLevel[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".java") {
			return nil
		}
		relPath, err := filepath.Rel(scanRoot, path)
		if err != nil {
			return err
		}
		sourceBytes, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		collected = append(collected, sourceFile{
			AbsPath: path,
			RelPath: filepath.ToSlash(relPath),
			Bytes:   sourceBytes,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(collected, func(i, j int) bool {
		return collected[i].RelPath < collected[j].RelPath
	})
	return collected, nil
}

func isExistingDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func compileTargetWithInputs(jdk JDK, cacheDir, targetPath string, options CompileOptions, inputs BuildInputs) (CompileResult, error) {
	sources, label, _, err := collectSources(targetPath)
	if err != nil {
		return CompileResult{}, err
	}
	return compileSourcesWithInputs(jdk, cacheDir, label, sources, options, inputs, true)
}

func buildJavacOptions(outDir string, classpath, processorPath []string, generatedDir, release string, enablePreview bool, extra ...string) []string {
	opts := make([]string, 0, 12+len(extra))
	if outDir != "" {
		opts = append(opts, "-d", outDir)
	}
	opts = append(opts, "-encoding", "UTF-8", "-parameters")
	opts = append(opts, extra...)
	if len(classpath) > 0 {
		opts = append(opts, "-cp", strings.Join(classpath, string(os.PathListSeparator)))
	}
	if len(processorPath) > 0 {
		opts = append(opts,
			"-proc:full",
			"-processorpath", strings.Join(processorPath, string(os.PathListSeparator)),
			"-s", generatedDir,
		)
	} else {
		opts = append(opts, "-proc:none")
	}
	if release != "" {
		opts = append(opts, "--release", release)
	}
	if enablePreview {
		opts = append(opts, "--enable-preview")
	}
	return opts
}

func runJavac(jdk JDK, cacheDir string, opts CompileOptions, javacOpts, filePaths []string) (string, bool, error) {
	if !opts.NoDaemon {
		response, err := sendDaemonRequest(jdk, cacheDir, encodeCompileRequest(javacOpts, filePaths))
		if err == nil {
			if !response.OK {
				return response.Diagnostics, true, &CompileError{Diagnostics: response.Diagnostics}
			}
			return response.Diagnostics, true, nil
		}
		var unavailableErr daemonUnavailableError
		if !errors.As(err, &unavailableErr) {
			return "", false, err
		}
	}
	output, err := compileDirect(jdk, javacOpts, filePaths)
	if err != nil {
		return output, false, &CompileError{Diagnostics: output}
	}
	return output, false, nil
}

type compileKeys struct {
	options  CompileOptions
	buildKey string
	entryDir string
	scopeKey string
}

func computeCompileKeys(jdk JDK, cacheDir, label string, sources []sourceFile, options CompileOptions, inputs BuildInputs) compileKeys {
	if options.EnablePreview && options.Release == "" && jdk.MajorVersion > 0 {
		options.Release = strconv.Itoa(jdk.MajorVersion)
	}

	allTokens := make([]string, 0, len(inputs.ClasspathTokens)+len(inputs.ProcessorTokens))
	allTokens = append(allTokens, inputs.ClasspathTokens...)
	allTokens = append(allTokens, inputs.ProcessorTokens...)

	buildKey := computeBuildKey(jdk, sources, options, allTokens...)
	return compileKeys{
		options:  options,
		buildKey: buildKey,
		entryDir: buildCacheEntryDir(cacheDir, buildKey),
		scopeKey: computeIncrementalScopeKey(jdk, label, sources, options, allTokens),
	}
}

func compileSourcesWithInputs(jdk JDK, cacheDir, label string, sources []sourceFile, options CompileOptions, inputs BuildInputs, inspectMain bool) (CompileResult, error) {
	start := time.Now()

	keys := computeCompileKeys(jdk, cacheDir, label, sources, options, inputs)
	effectiveOptions, buildKey, entryDir, scopeKey := keys.options, keys.buildKey, keys.entryDir, keys.scopeKey
	if effectiveOptions.KeysOnly {
		return CompileResult{BuildKey: buildKey, ClassesDir: filepath.Join(entryDir, "classes"), FileCount: len(sources)}, nil
	}

	if !effectiveOptions.NoCache {
		if meta, classesDir, ok := loadCacheEntry(entryDir); ok {
			return CompileResult{
				BuildKey:    buildKey,
				ClassesDir:  classesDir,
				MainClasses: meta.MainClasses,
				FileCount:   len(sources),
				CacheHit:    true,
				Duration:    time.Since(start),
			}, nil
		}
	}

	if incrementalResult, handled, err := tryIncrementalCompile(jdk, cacheDir, scopeKey, buildKey, entryDir, label, sources, effectiveOptions, inputs, inspectMain, start); err != nil {
		return CompileResult{}, err
	} else if handled {
		return incrementalResult, nil
	}

	tempRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tempRoot, 0o755); err != nil {
		return CompileResult{}, err
	}
	tempDir, err := os.MkdirTemp(tempRoot, "build-*")
	if err != nil {
		return CompileResult{}, err
	}
	defer os.RemoveAll(tempDir)

	tempClassesDir := filepath.Join(tempDir, "classes")
	if err := os.MkdirAll(tempClassesDir, 0o755); err != nil {
		return CompileResult{}, err
	}

	var generatedSrcDir string
	filePaths := make([]string, len(sources))
	for i, source := range sources {
		if source.AbsPath != "" {
			filePaths[i] = source.AbsPath
			continue
		}
		if generatedSrcDir == "" {
			generatedSrcDir, err = os.MkdirTemp(tempRoot, "gensrc-*")
			if err != nil {
				return CompileResult{}, err
			}
			defer os.RemoveAll(generatedSrcDir)
		}
		destPath := filepath.Join(generatedSrcDir, filepath.FromSlash(source.RelPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return CompileResult{}, err
		}
		if err := os.WriteFile(destPath, source.Bytes, 0o644); err != nil {
			return CompileResult{}, err
		}
		filePaths[i] = destPath
	}

	var tempGeneratedDir string
	if len(inputs.ProcessorPath) > 0 {
		tempGeneratedDir = filepath.Join(tempDir, "generated")
		if err := os.MkdirAll(tempGeneratedDir, 0o755); err != nil {
			return CompileResult{}, err
		}
	}
	javacOptions := buildJavacOptions(tempClassesDir, inputs.Classpath, inputs.ProcessorPath, tempGeneratedDir, effectiveOptions.Release, effectiveOptions.EnablePreview)

	diagnostics, usedWorker, err := runJavac(jdk, cacheDir, effectiveOptions, javacOptions, filePaths)
	if err != nil {
		return CompileResult{}, err
	}

	var mainClasses []MainCandidate
	if inspectMain {
		mainClasses, err = findMainClasses(tempClassesDir)
		if err != nil {
			return CompileResult{}, fmt.Errorf("inspect compiled classes: %w", err)
		}
	}

	meta := CacheMeta{
		SourceName:  label,
		MainClasses: mainClasses,
	}
	if err := commitCacheEntry(cacheDir, tempDir, entryDir, meta, effectiveOptions.NoCache); err != nil {
		return CompileResult{}, err
	}

	classesDir := filepath.Join(entryDir, "classes")
	if !effectiveOptions.NoCache && scopeKey != "" && len(sources) >= 2 {
		if incrementalState, err := buildFullIncState(buildKey, classesDir, sources, len(inputs.ProcessorPath) > 0); err == nil {
			_ = saveIncState(cacheDir, scopeKey, incrementalState)
		}
	}

	return CompileResult{
		BuildKey:      buildKey,
		ClassesDir:    classesDir,
		MainClasses:   mainClasses,
		FileCount:     len(sources),
		CompiledFiles: len(sources),
		CacheHit:      false,
		UsedWorker:    usedWorker,
		Diagnostics:   diagnostics,
		Duration:      time.Since(start),
	}, nil
}

func compileDirect(jdk JDK, options, filePaths []string) (string, error) {
	args := make([]string, 0, len(options)+len(filePaths))
	args = append(args, options...)
	args = append(args, filePaths...)
	cmd := exec.Command(jdk.Javac, args...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}
