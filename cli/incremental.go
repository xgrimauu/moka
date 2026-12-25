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
	"text/scanner"
	"time"
)

const incrementalFormatVersion = 5

type IncClassInfo struct {
	BinaryName     string   `json:"binary_name"`
	Public         bool     `json:"public,omitempty"`
	OwnerSource    string   `json:"owner_source"`
	ABIHash        string   `json:"abi_hash"`
	AnnotationHash string   `json:"annotation_hash"`
	Refs           []string `json:"refs,omitempty"`
	// Supers lists the project's classes among the superclass and interfaces.
	Supers []string `json:"supers,omitempty"`
	// DeclaresConstants is set when the class has a non-private compile-time constant.
	DeclaresConstants bool `json:"declares_constants,omitempty"`
}

type IncState struct {
	Version    int                     `json:"version"`
	BuildKey   string                  `json:"build_key"`
	FileHashes map[string]string       `json:"file_hashes"`
	Classes    map[string]IncClassInfo `json:"classes"`
	// ExtraOutputs lists the output files that are not in Classes: resources and module-info.class.
	ExtraOutputs []string `json:"extra_outputs,omitempty"`
	// AnnotationHashes holds hashJavaAnnotations per source; only builds with processors fill it.
	AnnotationHashes map[string]string `json:"annotation_hashes,omitempty"`
}

func (state *IncState) classpathABI() string {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(state.Classes)) {
		writeHashField(h, name)
		writeHashField(h, state.Classes[name].ABIHash)
	}
	return hex.EncodeToString(h.Sum(nil))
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

// ignoredAnnotations are the java.lang SOURCE-retention annotations no processor acts on; editing
// them must not force a full build.
var ignoredAnnotations = map[string]bool{
	"Override": true, "java.lang.Override": true,
	"SuppressWarnings": true, "java.lang.SuppressWarnings": true,
}

// hashJavaAnnotations hashes every annotation usage in Java source, in order: the qualified name and
// the balanced-paren argument text. Comments, string and char literals, text blocks, @interface
// declarations and ignoredAnnotations are skipped, and whitespace counts only where it separates two
// identifier characters.
func hashJavaAnnotations(source []byte) string {
	hasher := sha256.New()
	length := len(source)
	for pos := 0; pos < length; {
		if end := javaCommentEnd(source, pos); end > pos {
			pos = end
			continue
		}
		if char := source[pos]; char == '"' || char == '\'' {
			pos = javaLiteralEnd(source, pos)
			continue
		} else if char != '@' {
			pos++
			continue
		}
		var name []byte
		pos++
		for {
			start := skipJavaTrivia(source, pos)
			end := start
			for end < length && isJavaIdentByte(source[end]) {
				end++
			}
			if end == start {
				break
			}
			name = append(name, source[start:end]...)
			pos = end
			if next := skipJavaTrivia(source, end); next < length && source[next] == '.' {
				name = append(name, '.')
				pos = next + 1
				continue
			}
			break
		}
		if len(name) == 0 || string(name) == "interface" {
			continue
		}
		// An ignored annotation's arguments are still consumed, so nothing in them is hashed.
		var sink io.Writer = hasher
		if ignoredAnnotations[string(name)] {
			sink = io.Discard
		}
		sink.Write(name)
		if next := skipJavaTrivia(source, pos); next < length && source[next] == '(' {
			depth, spaced := 0, false
			var last byte
			for pos = next; pos < length; {
				if end := javaCommentEnd(source, pos); end > pos {
					pos, spaced = end, true
					continue
				}
				char := source[pos]
				if isJavaSpace(char) {
					pos, spaced = pos+1, true
					continue
				}
				if spaced && isJavaIdentByte(last) && isJavaIdentByte(char) {
					sink.Write([]byte{' '})
				}
				spaced = false
				end := pos + 1
				if char == '"' || char == '\'' {
					end = javaLiteralEnd(source, pos)
				}
				sink.Write(source[pos:end])
				last, pos = source[end-1], end
				if char == '(' {
					depth++
				} else if char == ')' {
					if depth--; depth == 0 {
						break
					}
				}
			}
		}
		sink.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hasher.Sum(nil)[:16])
}

// skipJavaTrivia returns the index of the first byte at or after pos that is not whitespace or comment.
func skipJavaTrivia(source []byte, pos int) int {
	for pos < len(source) {
		if end := javaCommentEnd(source, pos); end > pos {
			pos = end
		} else if isJavaSpace(source[pos]) {
			pos++
		} else {
			break
		}
	}
	return pos
}

// javaCommentEnd returns the index after the comment starting at pos, or pos if none starts there.
func javaCommentEnd(source []byte, pos int) int {
	if pos+1 >= len(source) || source[pos] != '/' {
		return pos
	}
	switch source[pos+1] {
	case '/':
		end := bytes.IndexAny(source[pos:], "\r\n")
		if end < 0 {
			return len(source)
		}
		return pos + end
	case '*':
		end := bytes.Index(source[pos+2:], []byte("*/"))
		if end < 0 {
			return len(source)
		}
		return pos + 2 + end + 2
	}
	return pos
}

// javaLiteralEnd returns the index after the string literal, char literal or text block at pos.
func javaLiteralEnd(source []byte, pos int) int {
	quote, closing := source[pos], source[pos:pos+1]
	if bytes.HasPrefix(source[pos:], []byte(`"""`)) {
		closing = source[pos : pos+3]
	}
	for end := pos + len(closing); end < len(source); end++ {
		switch {
		case source[end] == '\\':
			end++
		case len(closing) == 1 && (source[end] == '\n' || source[end] == '\r'):
			return end
		case source[end] == quote && bytes.HasPrefix(source[end:], closing):
			return end + len(closing)
		}
	}
	return len(source)
}

func isJavaSpace(char byte) bool {
	return char == ' ' || char == '\t' || char == '\r' || char == '\n' || char == '\f'
}

// isJavaIdentByte accepts ASCII identifier characters and every byte of a non-ASCII UTF-8 character.
func isJavaIdentByte(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '_' || char == '$' || char >= 0x80
}

func buildSourceOwnerLookup(sources []sourceFile) map[string]string {
	pkgBaseToRel := make(map[string]string, len(sources))
	for _, source := range sources {
		packageName := extractJavaPackage(source.Bytes)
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
	return pkgBaseToRel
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

// extractJavaPackage reads the package declaration, including annotated package-info.java files.
func extractJavaPackage(source []byte) string {
	pos := 0
	// Strip optional UTF-8 BOM.
	if bytes.HasPrefix(source, []byte{0xEF, 0xBB, 0xBF}) {
		pos = 3
	}
	pos = skipJavaTrivia(source, pos)
	if pos < len(source) && source[pos] == '@' {
		// Only scan annotated headers. Quoted values and comments may contain
		// "package" or delimiters, and annotations can have nested arguments.
		var s scanner.Scanner
		s.Init(bytes.NewReader(source[pos:]))
		s.Error = func(*scanner.Scanner, string) {} // Unknown syntax: fall back to a full build.
		depth := 0
		for {
			token := s.Scan()
			if token == scanner.EOF || s.ErrorCount != 0 {
				return ""
			}
			if depth == 0 {
				if token == scanner.Ident && s.TokenText() == "package" {
					pos += s.Offset
					break
				}
				if token == '{' || token == ';' {
					return ""
				}
			}
			switch token {
			case '(':
				depth++
			case ')':
				depth--
			}
		}
	}
	if pos+7 >= len(source) || string(source[pos:pos+7]) != "package" || isJavaIdentByte(source[pos+7]) {
		return ""
	}
	var builder strings.Builder
	for pos = skipJavaTrivia(source, pos+7); pos < len(source) && source[pos] != ';'; pos = skipJavaTrivia(source, pos+1) {
		builder.WriteByte(source[pos])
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
		BinaryName:        abi.BinaryName,
		Public:            abi.Public,
		OwnerSource:       resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel),
		ABIHash:           abi.ABIHash,
		AnnotationHash:    abi.AnnotationHash,
		Refs:              abi.Refs,
		Supers:            abi.Supers,
		DeclaresConstants: len(abi.Constants) > 0,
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

func buildFullIncState(buildKey, classesDir string, sources []sourceFile, hasProcessors bool) (*IncState, error) {
	pkgBaseToRel := buildSourceOwnerLookup(sources)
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
		info.Supers = filterInternalRefs(info.Supers, projectClasses)
		classes[relClassPath] = info
	}
	var annotationHashes map[string]string
	if hasProcessors {
		annotationHashes = make(map[string]string, len(sources))
		for _, source := range sources {
			annotationHashes[source.RelPath] = hashJavaAnnotations(source.Bytes)
		}
	}
	return &IncState{
		Version:          incrementalFormatVersion,
		BuildKey:         buildKey,
		FileHashes:       hashSourceFiles(sources),
		Classes:          classes,
		ExtraOutputs:     extraOutputs,
		AnnotationHashes: annotationHashes,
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
	// The new entry's digest follows from the bytes read to validate the previous one.
	var prevOutputs []sourceFile
	prevMeta, prevClassesDir, ok := loadCacheEntry(prevEntryDir, &prevOutputs)
	if !ok {
		return CompileResult{}, false, nil
	}

	fileHashes := hashSourceFiles(sources)
	sourceByRel := make(map[string]sourceFile, len(sources))
	for _, source := range sources {
		sourceByRel[source.RelPath] = source
	}

	// Bytecode records the type javac chose, not other packages searched via
	// wildcard imports. A new source can change that choice in unrelated files.
	if len(fileHashes) != len(prevState.FileHashes) {
		return CompileResult{}, false, nil
	}
	dirtySet := make(map[string]bool)
	for relPath, currentHash := range fileHashes {
		prevHash, exists := prevState.FileHashes[relPath]
		if !exists {
			return CompileResult{}, false, nil
		}
		if prevHash == currentHash {
			continue
		}
		// Fall back on module-info.java or package-info.java edits.
		baseName := path.Base(relPath)
		if baseName == "module-info.java" || baseName == "package-info.java" {
			return CompileResult{}, false, nil
		}
		dirtySet[relPath] = true
	}
	if len(dirtySet) == 0 || len(dirtySet)*100 > len(sources)*40 {
		return CompileResult{}, false, nil
	}

	pkgBaseToRel := buildSourceOwnerLookup(sources)
	hasProcessors := len(inputs.ProcessorPath) > 0

	// SOURCE-retention annotations leave no trace in class files, so compare the annotation usage in
	// the text: adding, removing or changing one can add, drop or change processor output.
	if hasProcessors {
		for relPath := range dirtySet {
			if hashJavaAnnotations(sourceByRel[relPath].Bytes) != prevState.AnnotationHashes[relPath] {
				return CompileResult{}, false, nil
			}
		}
	}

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

	// Classes of clean sources come from the previous entry; its stale classes of dirty sources are
	// shadowed by the sources on the command line.
	classpathEntries := make([]string, 0, len(inputs.Classpath)+2)
	classpathEntries = append(classpathEntries, roundOutputDir, prevClassesDir)
	classpathEntries = append(classpathEntries, inputs.Classpath...)

	// With module-info.class in -d, javac compiles the dirty sources as members of that module, which
	// cannot read the classpath. The previous classes join the module through --patch-module instead.
	var moduleOpts []string
	if slices.Contains(prevState.ExtraOutputs, "module-info.class") {
		data, err := os.ReadFile(filepath.Join(prevClassesDir, "module-info.class"))
		if err != nil {
			return CompileResult{}, false, err
		}
		moduleName, err := parseModuleName(data)
		if err != nil {
			return CompileResult{}, false, nil
		}
		moduleOpts = []string{"--patch-module", moduleName + "=" + prevClassesDir}
	}

	var compiledClasses map[string]IncClassInfo
	var finalDiagnostics, generatedDir string
	usedWorker := false
	// Binary names of dirty sources' classes whose ABI differs from the previous build.
	abiChangedClasses := make(map[string]bool)
	// Dirty sources whose constants were compared already; a later round compiles them the same way.
	constantsChecked := make(map[string]bool)

	for round := 0; ; round++ {
		dirtyRelPaths := slices.Sorted(maps.Keys(dirtySet))
		dirtyPaths := make([]string, len(dirtyRelPaths))
		for i, relPath := range dirtyRelPaths {
			dirtyPaths[i] = sourceByRel[relPath].AbsPath
		}

		if hasProcessors {
			generatedDir = filepath.Join(workDir, fmt.Sprintf("gen-%d", round))
			if err := os.MkdirAll(generatedDir, 0o755); err != nil {
				return CompileResult{}, false, err
			}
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
		uncheckedConstants := make(map[string]bool)
		for relPath := range dirtySet {
			if !constantsChecked[relPath] {
				constantsChecked[relPath] = true
				uncheckedConstants[relPath] = true
			}
		}

		// Check ABI and annotation changes for every dirty source.
		newBySource := make(map[string]map[string]IncClassInfo)
		abiChangedSources := make(map[string]bool)
		for _, classInfo := range compiledClasses {
			ownerClasses := newBySource[classInfo.OwnerSource]
			if ownerClasses == nil {
				ownerClasses = make(map[string]IncClassInfo)
				newBySource[classInfo.OwnerSource] = ownerClasses
			}
			ownerClasses[classInfo.BinaryName] = classInfo
		}

		// Moving a class or making it public can introduce the same ambiguity
		// without adding a source file. Resolve all names again in that case.
		for relPath := range dirtySet {
			prevClasses := sourceToPrevClasses[relPath]
			sourceClasses := newBySource[relPath]
			if len(prevClasses) != len(sourceClasses) {
				return CompileResult{}, false, nil
			}
			for binaryName, newClassInfo := range sourceClasses {
				prevClassInfo, existed := prevClasses[binaryName]
				if !existed || prevClassInfo.Public != newClassInfo.Public {
					return CompileResult{}, false, nil
				}
				if hasProcessors && prevClassInfo.AnnotationHash != newClassInfo.AnnotationHash {
					// Annotation changes can alter processor-generated classes: fall back to full compile.
					return CompileResult{}, false, nil
				}
				if prevClassInfo.ABIHash != newClassInfo.ABIHash {
					abiChangedSources[relPath] = true
					abiChangedClasses[binaryName] = true
				}
			}
		}

		// javac inlines constants into case labels and annotation values without referencing the
		// owner class, so the reverse graph misses those users. They count as ABI-changed: annotation
		// values are part of their ABI.
		constantClasses, err := constantChangedClasses(uncheckedConstants, sourceToPrevClasses, newBySource, prevClassesDir, roundOutputDir)
		if err != nil {
			return CompileResult{}, false, nil
		}
		// Generated sources are not scanned, and a generated user holds no reference to its constant.
		if hasProcessors && len(constantClasses) > 0 {
			return CompileResult{}, false, nil
		}
		constantUsers := inlinedConstantUsers(constantClasses, sources, dirtySet, prevState.Classes, sourceToPrevClasses, reverseBySource)
		maps.Copy(abiChangedSources, constantUsers)
		nextDependents := collectTransitiveDependents(abiChangedSources, dirtySet, reverseBySource)
		maps.Copy(nextDependents, constantUsers)
		if len(nextDependents) == 0 {
			break
		}
		if round == 1 || (len(dirtySet)+len(nextDependents))*100 > len(sources)*40 {
			return CompileResult{}, false, nil
		}
		for dependent := range nextDependents {
			dirtySet[dependent] = true
		}
	}

	if hasProcessors && len(abiChangedClasses) > 0 && staleGeneratedClass(prevState.Classes, abiChangedClasses, generatedDir) {
		return CompileResult{}, false, nil
	}

	// The next cache entry: a copy of the previous one without the classes of the dirty sources,
	// plus the compiled classes.
	stagingDir, err := os.MkdirTemp(tmpRoot, "build-*")
	if err != nil {
		return CompileResult{}, false, err
	}
	defer os.RemoveAll(stagingDir)
	stagingClassesDir := filepath.Join(stagingDir, "classes")
	if err := copyTree(prevClassesDir, stagingClassesDir); err != nil {
		return CompileResult{}, false, err
	}
	if err := removeOwnedClasses(stagingClassesDir, prevState.Classes, dirtySet); err != nil {
		return CompileResult{}, false, err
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

	// Combine the unchanged and recompiled classes before publishing their ABI. Generated classes kept
	// their bytes, so their entries carry over.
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
		classInfo.Supers = filterInternalRefs(classInfo.Supers, projectClasses)
		updatedClasses[relPath] = classInfo
	}

	// A new extra output falls back, so the previous list still holds; so does a changed annotation hash.
	state := &IncState{
		Version:          incrementalFormatVersion,
		BuildKey:         buildKey,
		FileHashes:       fileHashes,
		Classes:          updatedClasses,
		ExtraOutputs:     prevState.ExtraOutputs,
		AnnotationHashes: prevState.AnnotationHashes,
	}
	// Each dirty source compiled to the classes it had before, and anything else fell back, so the
	// entry holds the previous entry's files with new bytes for the compiled classes. Hash those
	// rather than read back the whole copy.
	for i, output := range prevOutputs {
		relPath := filepath.ToSlash(output.AbsPath[len(prevClassesDir)+1:])
		if _, compiled := compiledClasses[relPath]; compiled {
			data, err := os.ReadFile(filepath.Join(stagingClassesDir, filepath.FromSlash(relPath)))
			if err != nil {
				return CompileResult{}, false, err
			}
			prevOutputs[i].Bytes = data
		}
	}
	meta := CacheMeta{SourceName: label, MainClasses: mainClasses}
	if inspectMain {
		meta.ABI = state.classpathABI()
	}
	meta.Outputs = hashOutputFiles(prevClassesDir, meta.ABI, prevOutputs)
	if err := commitCacheEntry(cacheDir, stagingDir, entryDir, meta, false); err != nil {
		return CompileResult{}, false, err
	}
	_ = saveIncState(cacheDir, scopeKey, state)

	return CompileResult{
		BuildKey:      buildKey,
		ABI:           meta.ABI,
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

// staleGeneratedClass reports whether an earlier generated class that was not regenerated in the
// final round references a class whose ABI changed: its originating source was not recompiled, so
// the processor never saw the changed type. A class counts as regenerated when its top-level source
// is in the final round's -s dir: the class's own name, else the name with $-segments stripped from
// the right (a nested class), since generated top-level names such as Foo$DI contain $ too. Classes
// generated as bytecode or as secondary top-level classes never match, which errs toward a full build.
func staleGeneratedClass(prevClasses map[string]IncClassInfo, abiChangedClasses map[string]bool, generatedDir string) bool {
	for relPath, classInfo := range prevClasses {
		if classInfo.OwnerSource != "" || !slices.ContainsFunc(classInfo.Refs, func(ref string) bool { return abiChangedClasses[ref] }) {
			continue
		}
		name := strings.TrimSuffix(relPath, ".class")
		for {
			if _, err := os.Stat(filepath.Join(generatedDir, filepath.FromSlash(name)+".java")); err == nil {
				break
			}
			cut := strings.LastIndexByte(name, '$')
			if cut <= strings.LastIndexByte(name, '/') {
				return true
			}
			name = name[:cut]
		}
	}
	return false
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

// constantChangedClasses returns, mapped to their sources, the classes of the given dirty sources
// that may change what a constant use such as Consts.N or Sub.Inner.N compiles to: compared with
// its previous class file, its non-private constants (added ones too, which can shadow an inherited
// one), access flags, superclass or interfaces changed. Each dirty source compiled to the classes it
// had before, or the build fell back already. Only classes whose ABI changed are read, from the
// previous entry and the round's output.
func constantChangedClasses(dirtySources map[string]bool, sourceToPrevClasses, newBySource map[string]map[string]IncClassInfo, prevClassesDir, roundOutputDir string) (map[string]string, error) {
	changed := make(map[string]string)
	for relPath := range dirtySources {
		for binaryName, prevInfo := range sourceToPrevClasses[relPath] {
			if isLocalOrAnonymous(binaryName) || newBySource[relPath][binaryName].ABIHash == prevInfo.ABIHash {
				continue
			}
			classPath := filepath.FromSlash(strings.ReplaceAll(binaryName, ".", "/")) + ".class"
			prevABI, err := readClassABI(filepath.Join(prevClassesDir, classPath))
			if err != nil {
				return nil, err
			}
			newABI, err := readClassABI(filepath.Join(roundOutputDir, classPath))
			if err != nil {
				return nil, err
			}
			if prevABI.Hierarchy != newABI.Hierarchy || !maps.Equal(prevABI.Constants, newABI.Constants) {
				changed[binaryName] = relPath
			}
		}
	}
	return changed, nil
}

// isLocalOrAnonymous reports whether binaryName is a local or anonymous class ($1Local, $1), which
// no other file can name.
func isLocalOrAnonymous(binaryName string) bool {
	dollar := strings.LastIndexByte(binaryName, '$')
	return dollar >= 0 && dollar+1 < len(binaryName) && binaryName[dollar+1] >= '0' && binaryName[dollar+1] <= '9'
}

func readClassABI(classPath string) (classABIInfo, error) {
	data, err := os.ReadFile(classPath)
	if err != nil {
		return classABIInfo{}, err
	}
	return parseClassABI(data)
}

// inlinedConstantUsers returns the clean sources that may hold an inlined copy of a constant of
// constantClasses: those whose text spells, as an identifier, the top-level name of a possible
// qualifier. A case label or annotation value from another file names a constant through its
// class or a subtype that inherits it, qualified, imported or statically imported, and each of
// these spells the top-level name. The qualifiers are constantClasses, the dependents that declare
// constants (they may derive one from a changed constant, as in Other.M = Consts.N + 1), and the
// subtypes of both. Matches in comments and strings only add files to recompile.
func inlinedConstantUsers(constantClasses map[string]string, sources []sourceFile, dirtySet map[string]bool, prevClasses map[string]IncClassInfo, sourceToPrevClasses map[string]map[string]IncClassInfo, reverseBySource map[string]map[string]bool) map[string]bool {
	if len(constantClasses) == 0 {
		return nil
	}
	constantSources := make(map[string]bool)
	qualifiers := make([]string, 0, len(constantClasses))
	for binaryName, relPath := range constantClasses {
		constantSources[relPath] = true
		qualifiers = append(qualifiers, binaryName)
	}
	// The dependents are recompiled anyway, so they need no scan.
	dependents := collectTransitiveDependents(constantSources, nil, reverseBySource)
	for dependent := range dependents {
		for binaryName, classInfo := range sourceToPrevClasses[dependent] {
			if classInfo.DeclaresConstants {
				qualifiers = append(qualifiers, binaryName)
			}
		}
	}
	subtypes := make(map[string][]string)
	for _, classInfo := range prevClasses {
		for _, super := range classInfo.Supers {
			subtypes[super] = append(subtypes[super], classInfo.BinaryName)
		}
	}
	names := make(map[string]bool)
	seen := make(map[string]bool)
	for len(qualifiers) > 0 {
		binaryName := qualifiers[len(qualifiers)-1]
		qualifiers = qualifiers[:len(qualifiers)-1]
		if seen[binaryName] || isLocalOrAnonymous(binaryName) {
			continue
		}
		seen[binaryName] = true
		// A top-level class whose name holds $ is spelled whole; a nested one through its top-level name.
		simpleName := binaryName[strings.LastIndexByte(binaryName, '.')+1:]
		names[simpleName] = true
		if dollar := strings.IndexByte(simpleName, '$'); dollar > 0 {
			names[simpleName[:dollar]] = true
		}
		qualifiers = append(qualifiers, subtypes[binaryName]...)
		// A member class is also reached through the subtypes of its enclosing classes (Sub.Inner.N).
		if dollar := strings.LastIndexByte(binaryName, '$'); dollar > 0 {
			qualifiers = append(qualifiers, binaryName[:dollar])
		}
	}
	users := make(map[string]bool)
	for _, source := range sources {
		if !dirtySet[source.RelPath] && !dependents[source.RelPath] && mentionsIdentifier(source.Bytes, names) {
			users[source.RelPath] = true
		}
	}
	return users
}

// mentionsIdentifier reports whether source holds one of names as a whole identifier.
func mentionsIdentifier(source []byte, names map[string]bool) bool {
	for pos := 0; pos < len(source); {
		if !isJavaIdentByte(source[pos]) {
			pos++
			continue
		}
		start := pos
		for pos < len(source) && isJavaIdentByte(source[pos]) {
			pos++
		}
		if names[string(source[start:pos])] {
			return true
		}
	}
	return false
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

// copyTree copies every file under srcDir into dstDir, which must not exist yet. It clones the
// tree when the platform and file system allow it and copies file by file otherwise.
func copyTree(srcDir, dstDir string) error {
	if cloneTree(srcDir, dstDir) == nil {
		return nil
	}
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
