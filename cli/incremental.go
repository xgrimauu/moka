package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const incrementalFormatVersion = 2

type IncClassInfo struct {
	BinaryName     string   `json:"binary_name"`
	OwnerSource    string   `json:"owner_source"`
	ABIHash        string   `json:"abi_hash"`
	AnnotationHash string   `json:"annotation_hash"`
	Refs           []string `json:"refs,omitempty"`
}

type IncState struct {
	Version    int                     `json:"version"`
	BuildKey   string                  `json:"build_key"`
	FileHashes map[string]string       `json:"file_hashes"`
	Classes    map[string]IncClassInfo `json:"classes"`
	// ExtraOutputs lists the output files that are not in Classes: resources and module-info.class.
	ExtraOutputs []string `json:"extra_outputs,omitempty"`
}

func computeIncrementalScopeKey(jdk JDK, label string, sources []sourceFile, opts CompileOptions, tokens []string) string {
	if len(sources) < 2 || sources[0].AbsPath == "" {
		return ""
	}
	root := commonSourceRoot(sources)
	hasher := sha256.New()
	writeHashField(hasher, cacheFormatVersion)
	writeHashField(hasher, "inc-"+strconv.Itoa(incrementalFormatVersion))
	writeHashField(hasher, jdk.Fingerprint)
	writeHashField(hasher, label)
	writeHashField(hasher, root)
	writeHashField(hasher, opts.Release)
	writeHashField(hasher, strconv.FormatBool(opts.EnablePreview))
	writeHashField(hasher, strconv.Itoa(len(tokens)))
	for _, token := range tokens {
		writeHashField(hasher, token)
	}
	return hex.EncodeToString(hasher.Sum(nil)[:16])
}

func commonSourceRoot(sources []sourceFile) string {
	// Derive the scan root from the first file's AbsPath minus its RelPath.
	for _, source := range sources {
		if source.AbsPath == "" || source.RelPath == "" {
			continue
		}
		relNative := filepath.FromSlash(source.RelPath)
		if strings.HasSuffix(source.AbsPath, relNative) {
			root := strings.TrimSuffix(source.AbsPath, relNative)
			return filepath.Clean(root)
		}
	}
	return ""
}

func incStatePath(cacheDir, scopeKey string) string {
	return filepath.Join(cacheDir, "incremental", scopeKey+".json")
}

func loadIncState(cacheDir, scopeKey string) (*IncState, bool) {
	if scopeKey == "" {
		return nil, false
	}
	data, err := os.ReadFile(incStatePath(cacheDir, scopeKey))
	if err != nil {
		return nil, false
	}
	var state IncState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, false
	}
	if state.Version != incrementalFormatVersion || state.BuildKey == "" {
		return nil, false
	}
	return &state, true
}

func saveIncState(cacheDir, scopeKey string, state *IncState) error {
	if scopeKey == "" || state == nil {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomic(incStatePath(cacheDir, scopeKey), data)
}

func hashSourceFiles(sources []sourceFile) map[string]string {
	hashes := make(map[string]string, len(sources))
	for _, source := range sources {
		digest := sha256.Sum256(source.Bytes)
		hashes[source.RelPath] = hex.EncodeToString(digest[:16])
	}
	return hashes
}

func buildSourceOwnerLookup(sources []sourceFile) (pkgBaseToRel map[string]string, relToPkg map[string]string) {
	pkgBaseToRel = make(map[string]string, len(sources))
	relToPkg = make(map[string]string, len(sources))
	for _, source := range sources {
		packageName := extractJavaPackage(source.Bytes)
		relToPkg[source.RelPath] = packageName
		baseName := path.Base(source.RelPath)
		key := baseName
		if packageName != "" {
			key = packageName + "/" + baseName
		}
		if _, exists := pkgBaseToRel[key]; exists {
			pkgBaseToRel[key] = "" // ambiguous
		} else {
			pkgBaseToRel[key] = source.RelPath
		}
	}
	return pkgBaseToRel, relToPkg
}

func resolveClassOwner(relClassPath, sourceFile string, pkgBaseToRel map[string]string) string {
	if sourceFile == "" {
		return ""
	}
	classDir := path.Dir(relClassPath)
	packageName := ""
	if classDir != "." && classDir != "" {
		packageName = strings.ReplaceAll(classDir, "/", ".")
	}
	key := sourceFile
	if packageName != "" {
		key = packageName + "/" + sourceFile
	}
	return pkgBaseToRel[key]
}

// extractJavaPackage reads the package declaration from Java source, skipping comments and whitespace.
func extractJavaPackage(source []byte) string {
	pos, length := 0, len(source)
	skipWSAndComments := func() {
		for pos < length {
			char := source[pos]
			if char == ' ' || char == '\t' || char == '\r' || char == '\n' || char == '\f' {
				pos++
				continue
			}
			if char == '/' && pos+1 < length && source[pos+1] == '/' {
				pos += 2
				for pos < length && source[pos] != '\n' {
					pos++
				}
				continue
			}
			if char == '/' && pos+1 < length && source[pos+1] == '*' {
				pos += 2
				for pos+1 < length && !(source[pos] == '*' && source[pos+1] == '/') {
					pos++
				}
				if pos+1 < length {
					pos += 2
				}
				continue
			}
			break
		}
	}
	// Strip optional UTF-8 BOM.
	if length >= 3 && source[0] == 0xEF && source[1] == 0xBB && source[2] == 0xBF {
		pos = 3
	}
	skipWSAndComments()
	if pos+7 >= length || string(source[pos:pos+7]) != "package" {
		return ""
	}
	if pos+7 < length {
		nextChar := source[pos+7]
		if (nextChar >= 'a' && nextChar <= 'z') || (nextChar >= 'A' && nextChar <= 'Z') || (nextChar >= '0' && nextChar <= '9') || nextChar == '_' || nextChar == '$' {
			return ""
		}
	}
	pos += 7
	var builder strings.Builder
	for pos < length {
		skipWSAndComments()
		if pos >= length || source[pos] == ';' {
			break
		}
		builder.WriteByte(source[pos])
		pos++
	}
	return builder.String()
}

func scanIncClasses(dir string, pkgBaseToRel map[string]string) (classes map[string]IncClassInfo, extraOutputs []string, err error) {
	classes = make(map[string]IncClassInfo)
	err = filepath.WalkDir(dir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		relPath, err := filepath.Rel(dir, filePath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relPath)
		if !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
			extraOutputs = append(extraOutputs, relSlash)
			return nil
		}
		info, err := readIncClassInfo(filePath, relSlash, pkgBaseToRel)
		if err != nil {
			return err
		}
		classes[relSlash] = info
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return classes, extraOutputs, nil
}

func readIncClassInfo(filePath, relSlash string, pkgBaseToRel map[string]string) (IncClassInfo, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return IncClassInfo{}, err
	}
	abi, err := parseClassABI(data)
	if err != nil {
		return IncClassInfo{}, fmt.Errorf("parse ABI for %s: %w", relSlash, err)
	}
	return IncClassInfo{
		BinaryName:     abi.BinaryName,
		OwnerSource:    resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel),
		ABIHash:        abi.ABIHash,
		AnnotationHash: abi.AnnotationHash,
		Refs:           abi.Refs,
	}, nil
}

func filterInternalRefs(refs []string, projectClasses map[string]bool) []string {
	var internal []string
	for _, ref := range refs {
		if projectClasses[ref] {
			internal = append(internal, ref)
		}
	}
	return internal
}

func buildFullIncState(buildKey, classesDir string, sources []sourceFile) (*IncState, error) {
	pkgBaseToRel, _ := buildSourceOwnerLookup(sources)
	classes, extraOutputs, err := scanIncClasses(classesDir, pkgBaseToRel)
	if err != nil {
		return nil, err
	}
	projectClasses := make(map[string]bool, len(classes))
	for _, info := range classes {
		projectClasses[info.BinaryName] = true
	}
	for relClassPath, info := range classes {
		info.Refs = filterInternalRefs(info.Refs, projectClasses)
		classes[relClassPath] = info
	}
	return &IncState{
		Version:      incrementalFormatVersion,
		BuildKey:     buildKey,
		FileHashes:   hashSourceFiles(sources),
		Classes:      classes,
		ExtraOutputs: extraOutputs,
	}, nil
}

func tryIncrementalCompile(
	jdk JDK,
	cacheDir string,
	scopeKey string,
	buildKey string,
	entryDir string,
	label string,
	sources []sourceFile,
	opts CompileOptions,
	inputs BuildInputs,
	inspectMain bool,
	start time.Time,
) (CompileResult, bool, error) {
	if opts.NoCache || scopeKey == "" || len(sources) < 2 {
		return CompileResult{}, false, nil
	}

	prevState, ok := loadIncState(cacheDir, scopeKey)
	if !ok {
		return CompileResult{}, false, nil
	}
	prevEntryDir := buildCacheEntryDir(cacheDir, prevState.BuildKey)
	prevMeta, prevClassesDir, ok := loadCacheEntry(prevEntryDir)
	if !ok {
		return CompileResult{}, false, nil
	}

	fileHashes := hashSourceFiles(sources)
	sourceByRel := make(map[string]sourceFile, len(sources))
	for _, source := range sources {
		sourceByRel[source.RelPath] = source
	}

	var added, modified []string
	for relPath, currentHash := range fileHashes {
		prevHash, exists := prevState.FileHashes[relPath]
		if exists && prevHash == currentHash {
			continue
		}
		// Fall back on module-info.java or package-info.java edits.
		baseName := path.Base(relPath)
		if baseName == "module-info.java" || baseName == "package-info.java" {
			return CompileResult{}, false, nil
		}
		if !exists {
			added = append(added, relPath)
		} else {
			modified = append(modified, relPath)
		}
	}
	for relPath := range prevState.FileHashes {
		if _, exists := fileHashes[relPath]; !exists {
			// File deleted: fall back to clean full compile for soundness.
			return CompileResult{}, false, nil
		}
	}
	if len(added) == 0 && len(modified) == 0 {
		return CompileResult{}, false, nil
	}

	pkgBaseToRel, relToPkg := buildSourceOwnerLookup(sources)
	hasProcessors := len(inputs.ProcessorPath) > 0

	// Build indexes from previous state.
	classToSource := make(map[string]string, len(prevState.Classes))
	sourceToPrevClasses := make(map[string]map[string]IncClassInfo)
	for _, classInfo := range prevState.Classes {
		if classInfo.OwnerSource == "" {
			if !hasProcessors {
				return CompileResult{}, false, nil
			}
			continue
		}
		classToSource[classInfo.BinaryName] = classInfo.OwnerSource
		ownerClasses := sourceToPrevClasses[classInfo.OwnerSource]
		if ownerClasses == nil {
			ownerClasses = make(map[string]IncClassInfo)
			sourceToPrevClasses[classInfo.OwnerSource] = ownerClasses
		}
		ownerClasses[classInfo.BinaryName] = classInfo
	}

	// Reverse dependency graph: ownerSource -> set of dependent sources.
	reverseBySource := make(map[string]map[string]bool)
	for _, classInfo := range prevState.Classes {
		if classInfo.OwnerSource == "" {
			continue
		}
		for _, ref := range classInfo.Refs {
			targetSource := classToSource[ref]
			if targetSource != "" && targetSource != classInfo.OwnerSource {
				if reverseBySource[targetSource] == nil {
					reverseBySource[targetSource] = make(map[string]bool)
				}
				reverseBySource[targetSource][classInfo.OwnerSource] = true
			}
		}
	}

	dirtySet := make(map[string]bool)
	for _, relPath := range modified {
		dirtySet[relPath] = true
	}
	if len(added) > 0 {
		addedPackages := make(map[string]bool)
		for _, relPath := range added {
			dirtySet[relPath] = true
			addedPackages[relToPkg[relPath]] = true
		}
		// Include same-package files when new classes are added to catch wildcard shadowing.
		for relPath, packageName := range relToPkg {
			if addedPackages[packageName] {
				dirtySet[relPath] = true
			}
		}
	}

	if len(dirtySet)*100 > len(sources)*40 {
		return CompileResult{}, false, nil
	}

	tmpRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return CompileResult{}, false, err
	}
	workDir, err := os.MkdirTemp(tmpRoot, "inc-*")
	if err != nil {
		return CompileResult{}, false, err
	}
	defer os.RemoveAll(workDir)
	// Rounds compile into a small dir seeded with the previous resources and module-info.class, so
	// processors find their earlier resources in CLASS_OUTPUT; earlier generated classes stay
	// readable on the classpath. It must be named "classes" like a full build's output: avaje's
	// APContext strips "/classes" from CLASS_OUTPUT to place avaje-processors.txt beside it.
	roundOutputDir := filepath.Join(workDir, "classes")
	if err := seedExtraOutputs(prevClassesDir, roundOutputDir, prevState.ExtraOutputs); err != nil {
		return CompileResult{}, false, err
	}

	// The next cache entry: a copy of the previous one without the classes of the dirty sources.
	// It is built once the build is known to succeed, or before round 1 when this build removed
	// classes, because the previous entry would still provide them to javac.
	var stagingDir, stagingClassesDir string
	defer func() {
		if stagingDir != "" {
			_ = os.RemoveAll(stagingDir)
		}
	}()
	stageEntry := func() error {
		var err error
		if stagingDir, err = os.MkdirTemp(tmpRoot, "build-*"); err != nil {
			return err
		}
		stagingClassesDir = filepath.Join(stagingDir, "classes")
		if err := copyTree(prevClassesDir, stagingClassesDir); err != nil {
			return err
		}
		return removeOwnedClasses(stagingClassesDir, prevState.Classes, dirtySet)
	}

	// Classes of clean sources come from the previous entry; its stale classes of dirty sources are
	// shadowed by the sources on the command line.
	classpathEntries := make([]string, 0, len(inputs.Classpath)+2)
	classpathEntries = append(classpathEntries, roundOutputDir, prevClassesDir)
	classpathEntries = append(classpathEntries, inputs.Classpath...)

	// With module-info.class in -d, javac compiles the dirty sources as members of that module, which
	// cannot read the classpath. The previous classes join the module through --patch-module instead.
	var moduleName string
	if slices.Contains(prevState.ExtraOutputs, "module-info.class") {
		data, err := os.ReadFile(filepath.Join(prevClassesDir, "module-info.class"))
		if err != nil {
			return CompileResult{}, false, err
		}
		if moduleName, err = parseModuleName(data); err != nil {
			return CompileResult{}, false, nil
		}
	}

	var compiledClasses map[string]IncClassInfo
	var finalDiagnostics string
	usedWorker := false

	for round := 0; ; round++ {
		dirtyRelPaths := slices.Sorted(maps.Keys(dirtySet))
		dirtyPaths := make([]string, len(dirtyRelPaths))
		for i, relPath := range dirtyRelPaths {
			dirtyPaths[i] = sourceByRel[relPath].AbsPath
		}

		var generatedDir string
		if hasProcessors {
			generatedDir = filepath.Join(workDir, fmt.Sprintf("gen-%d", round))
			if err := os.MkdirAll(generatedDir, 0o755); err != nil {
				return CompileResult{}, false, err
			}
		}
		var moduleOpts []string
		if moduleName != "" {
			moduleOpts = []string{"--patch-module", moduleName + "=" + classpathEntries[1]}
		}
		javacOpts := buildJavacOptions(roundOutputDir, classpathEntries, inputs.ProcessorPath, generatedDir, opts.Release, opts.EnablePreview, moduleOpts...)

		diagnostics, workerOK, compileErr := runJavac(jdk, cacheDir, opts, javacOpts, dirtyPaths)
		if compileErr != nil {
			return CompileResult{}, true, compileErr
		}
		usedWorker = workerOK
		finalDiagnostics = diagnostics

		var consistent bool
		compiledClasses, consistent, err = inspectRoundOutput(roundOutputDir, prevClassesDir, prevState.Classes, dirtySet, pkgBaseToRel)
		if err != nil || !consistent {
			return CompileResult{}, false, nil
		}

		// Check ABI and annotation changes for every dirty source.
		newBySource := make(map[string]map[string]IncClassInfo)
		compiledNames := make(map[string]bool, len(compiledClasses))
		abiChangedSources := make(map[string]bool)
		for _, classInfo := range compiledClasses {
			ownerClasses := newBySource[classInfo.OwnerSource]
			if ownerClasses == nil {
				ownerClasses = make(map[string]IncClassInfo)
				newBySource[classInfo.OwnerSource] = ownerClasses
			}
			ownerClasses[classInfo.BinaryName] = classInfo
			compiledNames[classInfo.BinaryName] = true
		}

		classRemoved := false
		for relPath := range dirtySet {
			prevClasses := sourceToPrevClasses[relPath]
			sourceClasses := newBySource[relPath]
			for prevBinaryName := range prevClasses {
				if !compiledNames[prevBinaryName] {
					classRemoved = true
				}
			}
			if len(prevClasses) != len(sourceClasses) {
				if hasProcessors {
					return CompileResult{}, false, nil
				}
				abiChangedSources[relPath] = true
				continue
			}
			for binaryName, newClassInfo := range sourceClasses {
				prevClassInfo, existed := prevClasses[binaryName]
				if !existed {
					if hasProcessors {
						return CompileResult{}, false, nil
					}
					abiChangedSources[relPath] = true
					break
				}
				if hasProcessors && prevClassInfo.AnnotationHash != newClassInfo.AnnotationHash {
					// Annotation changes can alter processor-generated classes: fall back to full compile.
					return CompileResult{}, false, nil
				}
				if prevClassInfo.ABIHash != newClassInfo.ABIHash {
					abiChangedSources[relPath] = true
					break
				}
			}
		}

		nextDependents := collectTransitiveDependents(abiChangedSources, dirtySet, reverseBySource)
		if len(nextDependents) == 0 && (round == 1 || !classRemoved) {
			break
		}
		if round == 1 || (len(dirtySet)+len(nextDependents))*100 > len(sources)*40 {
			return CompileResult{}, false, nil
		}
		for dependent := range nextDependents {
			dirtySet[dependent] = true
		}
		if classRemoved {
			// Round 1 must not see the removed classes, which the previous entry still holds.
			if err := stageEntry(); err != nil {
				return CompileResult{}, false, err
			}
			classpathEntries[1] = stagingClassesDir
		}
	}

	if stagingDir == "" {
		if err := stageEntry(); err != nil {
			return CompileResult{}, false, err
		}
	}
	for relPath := range compiledClasses {
		dstPath := filepath.Join(stagingClassesDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return CompileResult{}, false, err
		}
		if err := os.Rename(filepath.Join(roundOutputDir, filepath.FromSlash(relPath)), dstPath); err != nil {
			return CompileResult{}, false, err
		}
	}

	var mainClasses []MainCandidate
	if inspectMain {
		var newMainClasses []MainCandidate
		for relPath := range compiledClasses {
			candidate, isMain, err := readMainCandidate(filepath.Join(stagingClassesDir, filepath.FromSlash(relPath)))
			if err != nil {
				return CompileResult{}, false, fmt.Errorf("inspect compiled classes: %w", err)
			}
			if isMain {
				newMainClasses = append(newMainClasses, candidate)
			}
		}
		mainClasses = mergeMainCandidates(prevMeta.MainClasses, sourceToPrevClasses, dirtySet, newMainClasses)
	}

	meta := CacheMeta{
		SourceName:  label,
		MainClasses: mainClasses,
	}
	if err := commitCacheEntry(cacheDir, stagingDir, entryDir, meta, false); err != nil {
		return CompileResult{}, false, err
	}

	// Persist updated incremental state. Generated classes kept their bytes, so their entries carry over.
	updatedClasses := make(map[string]IncClassInfo, len(prevState.Classes)+len(compiledClasses))
	projectClasses := make(map[string]bool, len(prevState.Classes)+len(compiledClasses))
	for relPath, classInfo := range prevState.Classes {
		if dirtySet[classInfo.OwnerSource] {
			continue
		}
		updatedClasses[relPath] = classInfo
		projectClasses[classInfo.BinaryName] = true
	}
	for relPath, classInfo := range compiledClasses {
		updatedClasses[relPath] = classInfo
		projectClasses[classInfo.BinaryName] = true
	}
	for relPath, classInfo := range compiledClasses {
		classInfo.Refs = filterInternalRefs(classInfo.Refs, projectClasses)
		updatedClasses[relPath] = classInfo
	}

	// A new extra output falls back, so the previous list still holds.
	_ = saveIncState(cacheDir, scopeKey, &IncState{
		Version:      incrementalFormatVersion,
		BuildKey:     buildKey,
		FileHashes:   fileHashes,
		Classes:      updatedClasses,
		ExtraOutputs: prevState.ExtraOutputs,
	})

	return CompileResult{
		BuildKey:      buildKey,
		ClassesDir:    filepath.Join(entryDir, "classes"),
		MainClasses:   mainClasses,
		FileCount:     len(sources),
		CompiledFiles: len(dirtySet),
		Incremental:   true,
		CacheHit:      false,
		UsedWorker:    usedWorker,
		Diagnostics:   finalDiagnostics,
		Duration:      time.Since(start),
	}, true, nil
}

// seedExtraOutputs creates dstDir with a copy of the previous resources and module-info.class.
// The state lists them, so the previous output is not walked.
func seedExtraOutputs(srcDir, dstDir string, extraOutputs []string) error {
	if err := os.Mkdir(dstDir, 0o755); err != nil {
		return err
	}
	jobs := make([]copyJob, 0, len(extraOutputs))
	madeDirs := map[string]bool{dstDir: true}
	for _, relPath := range extraOutputs {
		dstPath := filepath.Join(dstDir, filepath.FromSlash(relPath))
		if parent := filepath.Dir(dstPath); !madeDirs[parent] {
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return err
			}
			madeDirs[parent] = true
		}
		jobs = append(jobs, copyJob{src: filepath.Join(srcDir, filepath.FromSlash(relPath)), dst: dstPath})
	}
	return runCopyJobsParallel(jobs)
}

// inspectRoundOutput walks the round's output dir after javac and returns the classes compiled
// from dirty sources. consistent is false when javac or a processor wrote anything else: a new
// file that no dirty source owns, a class at a path a clean source owns (a full build reports a
// duplicate class), or bytes that differ from the previous entry's in a generated class, resource or
// module-info.class.
func inspectRoundOutput(outputDir, prevClassesDir string, prevClasses map[string]IncClassInfo, dirtySet map[string]bool, pkgBaseToRel map[string]string) (compiled map[string]IncClassInfo, consistent bool, err error) {
	compiled = make(map[string]IncClassInfo)
	consistent = true
	err = filepath.WalkDir(outputDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relPath, err := filepath.Rel(outputDir, filePath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relPath)
		if strings.HasSuffix(relSlash, ".class") && entry.Name() != "module-info.class" {
			prevInfo, existed := prevClasses[relSlash]
			if existed && prevInfo.OwnerSource != "" && !dirtySet[prevInfo.OwnerSource] {
				consistent = false
				return filepath.SkipAll
			}
			// Compiled: never in the previous output, or owned by a dirty source.
			if !existed || prevInfo.OwnerSource != "" {
				classInfo, err := readIncClassInfo(filePath, relSlash, pkgBaseToRel)
				if err != nil {
					return err
				}
				if !dirtySet[classInfo.OwnerSource] {
					consistent = false
					return filepath.SkipAll
				}
				compiled[relSlash] = classInfo
				return nil
			}
		}
		same, err := sameFileBytes(filePath, filepath.Join(prevClassesDir, relPath))
		if err != nil {
			return err
		}
		if !same {
			consistent = false
			return filepath.SkipAll
		}
		return nil
	})
	return compiled, consistent, err
}

// sameFileBytes reports whether outputPath has the bytes of prevPath; false when prevPath does not exist.
func sameFileBytes(outputPath, prevPath string) (bool, error) {
	prevData, err := os.ReadFile(prevPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	outputData, err := os.ReadFile(outputPath)
	if err != nil {
		return false, err
	}
	return bytes.Equal(prevData, outputData), nil
}

// removeOwnedClasses deletes from classesDir the previous class files owned by the given sources.
func removeOwnedClasses(classesDir string, prevClasses map[string]IncClassInfo, owners map[string]bool) error {
	for relPath, classInfo := range prevClasses {
		if !owners[classInfo.OwnerSource] {
			continue
		}
		if err := os.Remove(filepath.Join(classesDir, filepath.FromSlash(relPath))); err != nil {
			return err
		}
	}
	return nil
}

func collectTransitiveDependents(
	abiChangedSources map[string]bool,
	alreadyDirty map[string]bool,
	reverseBySource map[string]map[string]bool,
) map[string]bool {
	dependents := make(map[string]bool)
	var queue []string
	seen := make(map[string]bool)

	enqueue := func(sourcePath string) {
		if seen[sourcePath] {
			return
		}
		seen[sourcePath] = true
		if !alreadyDirty[sourcePath] {
			dependents[sourcePath] = true
		}
		queue = append(queue, sourcePath)
	}

	for sourcePath := range abiChangedSources {
		seen[sourcePath] = true
		for dependent := range reverseBySource[sourcePath] {
			enqueue(dependent)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for dependent := range reverseBySource[current] {
			enqueue(dependent)
		}
	}
	return dependents
}

type copyJob struct {
	src string
	dst string
}

func runCopyJobsParallel(jobs []copyJob) error {
	if len(jobs) == 0 {
		return nil
	}
	workers := min(8, len(jobs))
	jobsCh := make(chan copyJob, len(jobs))
	for _, job := range jobs {
		jobsCh <- job
	}
	close(jobsCh)

	var (
		waitGroup sync.WaitGroup
		errMutex  sync.Mutex
		firstErr  error
	)
	for range workers {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for job := range jobsCh {
				errMutex.Lock()
				failed := firstErr != nil
				errMutex.Unlock()
				if failed {
					return
				}
				if err := copySingleFile(job.src, job.dst); err != nil {
					errMutex.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMutex.Unlock()
					return
				}
			}
		}()
	}
	waitGroup.Wait()
	return firstErr
}

// copyTree copies every file under srcDir into dstDir, which must not exist yet.
func copyTree(srcDir, dstDir string) error {
	return copyClassesDir(srcDir, dstDir)
}

func copySingleFile(srcPath, dstPath string) error {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = dstFile.Close()
		return err
	}
	return dstFile.Close()
}

func mergeMainCandidates(
	prevMainClasses []MainCandidate,
	sourceToPrevClasses map[string]map[string]IncClassInfo,
	dirtySet map[string]bool,
	newMainClasses []MainCandidate,
) []MainCandidate {
	removed := make(map[string]bool)
	for relPath := range dirtySet {
		for binaryName := range sourceToPrevClasses[relPath] {
			removed[binaryName] = true
		}
	}
	byName := make(map[string]MainCandidate, len(prevMainClasses)+len(newMainClasses))
	for _, candidate := range prevMainClasses {
		if !removed[candidate.ClassName] {
			byName[candidate.ClassName] = candidate
		}
	}
	for _, candidate := range newMainClasses {
		byName[candidate.ClassName] = candidate
	}
	merged := slices.Collect(maps.Values(byName))
	sortMainCandidates(merged)
	return merged
}
