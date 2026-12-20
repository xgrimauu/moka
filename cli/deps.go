package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type DepInfo struct {
	Name           string
	Kind           string // "local-dir", "local-jar", "git", "maven", "processor", "local-proc"
	Spec           string
	ClasspathEntry string
	SourceDir      string // Project directory for navigation in source dependencies.
	ResourcesDir   string
	CacheToken     string
	UsesReflection bool
}

type ResolvedDeps struct {
	Entries          []DepInfo
	ProcessorEntries []DepInfo
	TestEntries      []DepInfo
}

func (deps ResolvedDeps) Classpaths() []string {
	return uniquePaths(deps.Entries)
}

func (deps ResolvedDeps) CacheTokens() []string {
	return collectTokens(deps.Entries)
}

func (deps ResolvedDeps) ProcessorPaths() []string {
	return uniquePaths(deps.ProcessorEntries)
}

func (deps ResolvedDeps) ProcessorTokens() []string {
	return collectTokens(deps.ProcessorEntries)
}

func (deps ResolvedDeps) TestClasspaths() []string {
	return uniquePaths(deps.TestEntries)
}

func (deps ResolvedDeps) TestCacheTokens() []string {
	return collectTokens(deps.TestEntries)
}

func (deps ResolvedDeps) BuildInputs() BuildInputs {
	return BuildInputs{
		Classpath:       deps.Classpaths(),
		ClasspathTokens: deps.CacheTokens(),
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
}

func (deps ResolvedDeps) AllEntries() []DepInfo {
	allEntries := make([]DepInfo, 0, len(deps.Entries)+len(deps.ProcessorEntries)+len(deps.TestEntries))
	allEntries = append(allEntries, deps.Entries...)
	allEntries = append(allEntries, deps.ProcessorEntries...)
	allEntries = append(allEntries, deps.TestEntries...)
	return allEntries
}

func uniquePaths(entries []DepInfo) []string {
	seen := make(map[string]bool, len(entries))
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		for _, path := range []string{entry.ClasspathEntry, entry.ResourcesDir} {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func collectTokens(entries []DepInfo) []string {
	tokens := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.CacheToken != "" {
			tokens = append(tokens, entry.CacheToken)
		}
	}
	return tokens
}

func checkProcessorSupported(coord mavenCoord) error {
	if strings.EqualFold(coord.Group, "org.projectlombok") && strings.EqualFold(coord.Artifact, "lombok") {
		return fmt.Errorf("org.projectlombok:lombok mutates javac internals and is unsupported in moka; use standard JSR-269 processors or Java records")
	}
	return nil
}

type gitDepSpec struct {
	URL string
	Ref string
}

func parseGitSpec(spec string) (gitDepSpec, error) {
	spec = strings.TrimSpace(spec)
	atIndex := strings.LastIndexByte(spec, '@')
	if atIndex <= 0 || atIndex == len(spec)-1 {
		return gitDepSpec{}, fmt.Errorf("invalid git dependency %q (expected <repo>@<tag-or-commit>)", spec)
	}
	rawURL := spec[:atIndex]
	ref := spec[atIndex+1:]
	if !strings.Contains(rawURL, "://") && !strings.HasPrefix(rawURL, "git@") {
		rawURL = "https://" + rawURL
		if !strings.HasSuffix(rawURL, ".git") {
			rawURL += ".git"
		}
	}
	return gitDepSpec{URL: rawURL, Ref: ref}, nil
}

func normalizeGitRepoKey(rawURL string) string {
	normalized := strings.TrimSpace(rawURL)
	normalized = strings.TrimSuffix(normalized, ".git")
	normalized = strings.TrimSuffix(normalized, "/")
	return normalized
}

func gitCachedSourceDir(cacheDir, commit string) string {
	return filepath.Join(cacheDir, "deps", "git", commit)
}

func fetchGitSource(cacheDir, url, ref, expectedCommit, expectedSHA string) (commit, shaHex, dir string, err error) {
	if expectedCommit != "" {
		existingDir := gitCachedSourceDir(cacheDir, expectedCommit)
		if isExistingDir(existingDir) {
			actualSHA, hashErr := hashSourceTree(existingDir)
			if hashErr != nil {
				return "", "", "", hashErr
			}
			if expectedSHA != "" && actualSHA != expectedSHA {
				return "", "", "", fmt.Errorf("cached git source %s (%s) sha256 mismatch: expected %s, got %s", url, expectedCommit, expectedSHA, actualSHA)
			}
			return expectedCommit, actualSHA, existingDir, nil
		}
	}

	tmpRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return "", "", "", err
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "git-fetch-*")
	if err != nil {
		return "", "", "", err
	}
	defer os.RemoveAll(tmpDir)

	fetchTarget := ref
	if expectedCommit != "" {
		fetchTarget = expectedCommit
	}

	if output, err := runGit(tmpDir, "init", "-q"); err != nil {
		return "", "", "", fmt.Errorf("git init: %w: %s", err, output)
	}
	if _, err := runGit(tmpDir, "fetch", "-q", "--depth", "1", url, fetchTarget); err != nil {
		// Fall back to full fetch when fetching an untagged commit SHA.
		if output, fetchErr := runGit(tmpDir, "fetch", "-q", url); fetchErr != nil {
			return "", "", "", fmt.Errorf("git fetch %s %s: %w: %s", url, fetchTarget, fetchErr, output)
		}
		if output, checkoutErr := runGit(tmpDir, "checkout", "-q", "--detach", fetchTarget); checkoutErr != nil {
			return "", "", "", fmt.Errorf("git checkout %s %s: %w: %s", url, fetchTarget, checkoutErr, output)
		}
	} else {
		if output, err := runGit(tmpDir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
			return "", "", "", fmt.Errorf("git checkout FETCH_HEAD for %s: %w: %s", url, err, output)
		}
	}

	headOutput, err := runGit(tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse HEAD: %w: %s", err, headOutput)
	}
	commit = strings.TrimSpace(headOutput)
	if expectedCommit != "" && commit != expectedCommit {
		return "", "", "", fmt.Errorf("git commit mismatch for %s: expected %s, got %s", url, expectedCommit, commit)
	}

	if err := os.RemoveAll(filepath.Join(tmpDir, ".git")); err != nil {
		return "", "", "", err
	}

	shaHex, err = hashSourceTree(tmpDir)
	if err != nil {
		return "", "", "", err
	}
	if expectedSHA != "" && shaHex != expectedSHA {
		return "", "", "", fmt.Errorf("git source sha256 mismatch for %s (%s): expected %s, got %s", url, commit, expectedSHA, shaHex)
	}

	finalDir := gitCachedSourceDir(cacheDir, commit)
	if err := os.MkdirAll(filepath.Dir(finalDir), 0o755); err != nil {
		return "", "", "", err
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		if isExistingDir(finalDir) {
			return commit, shaHex, finalDir, nil
		}
		return "", "", "", fmt.Errorf("cache git source %s: %w", url, err)
	}
	return commit, shaHex, finalDir, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func hashSourceTree(dir string) (string, error) {
	var relPaths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != dir && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".java") && name != manifestFileName {
			return nil
		}
		relPath, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, relPath)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(relPaths)

	hasher := sha256.New()
	for _, relPath := range relPaths {
		content, err := os.ReadFile(filepath.Join(dir, relPath))
		if err != nil {
			return "", err
		}
		writeHashField(hasher, filepath.ToSlash(relPath))
		writeHashBytes(hasher, content)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func hashFileSHA256(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	checksum := sha256.Sum256(content)
	return hex.EncodeToString(checksum[:]), nil
}

// Local JARs can be rebuilt between invocations. Memoize their compile-time
// interface by content so unchanged JARs don't need another full class scan.
func localJarToken(cacheDir, jarPath string, data []byte, hasProcessors bool) string {
	contentHash := sha256.Sum256(data)
	digest := hex.EncodeToString(contentHash[:])
	fallback := "jar:" + digest
	if hasProcessors {
		return fallback
	}
	abiPath := filepath.Join(cacheDir, "incremental", cacheFormatVersion, digest)
	prefix := "jar-abi:" + filepath.Base(jarPath) + ":"
	checksum := func(sum []byte) [sha256.Size]byte {
		return sha256.Sum256(append(contentHash[:], sum...))
	}
	if record, err := os.ReadFile(abiPath); err == nil && len(record) == 2*sha256.Size {
		sum := record[:sha256.Size]
		check := checksum(sum)
		if bytes.Equal(check[:], record[sha256.Size:]) {
			return prefix + hex.EncodeToString(sum)
		}
	}
	jar, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fallback
	}

	h := sha256.New()
	for _, file := range jar.File {
		if file.FileInfo().IsDir() {
			continue
		}
		// javac can implicitly compile sources from the classpath.
		if strings.HasSuffix(file.Name, ".java") {
			return fallback
		}
		// Include versioned entry paths and hash module descriptors, the
		// multi-release manifest and other resources in full.
		writeHashField(h, file.Name)
		r, err := file.Open()
		if err != nil {
			return fallback
		}
		if !strings.HasSuffix(file.Name, ".class") || filepath.Base(file.Name) == "module-info.class" {
			resource := sha256.New()
			_, err = io.Copy(resource, r)
			r.Close()
			if err != nil {
				return fallback
			}
			writeHashBytes(h, resource.Sum(nil))
			continue
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return fallback
		}
		abi, err := parseClassABI(data)
		if err != nil {
			return fallback
		}
		writeHashField(h, abi.ABIHash)
	}
	sum := h.Sum(nil)
	check := checksum(sum)
	_ = writeFileAtomic(abiPath, append(sum, check[:]...))
	return prefix + hex.EncodeToString(sum)
}

func lockedJarsToDeps(cacheDir string, jars []LockedJar, kind, tokenPrefix string) []DepInfo {
	entries := make([]DepInfo, 0, len(jars))
	for _, jar := range jars {
		entries = append(entries, DepInfo{
			Name:           jar.Coord,
			Kind:           kind,
			Spec:           jar.Coord,
			ClasspathEntry: mavenCachedJarPath(cacheDir, jar.SHA256),
			CacheToken:     tokenPrefix + jar.SHA256,
			UsesReflection: jar.UsesReflection,
		})
	}
	return entries
}

func newDepAppender(target *[]DepInfo) func(DepInfo) {
	seen := make(map[string]bool)
	return func(entry DepInfo) {
		key := entry.Kind + ":" + entry.ClasspathEntry
		if seen[key] {
			return
		}
		seen[key] = true
		*target = append(*target, entry)
	}
}

func resolveProjectDeps(jdk JDK, cacheDir, projectDir string, rootManifest *Manifest, opts CompileOptions, forceSync bool) (ResolvedDeps, error) {
	if rootManifest == nil {
		return ResolvedDeps{}, nil
	}

	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return ResolvedDeps{}, err
	}

	manifestHash, hasRemote, err := computeRemoteManifestHash(absProjectDir, rootManifest)
	if err != nil {
		return ResolvedDeps{}, err
	}

	var lockfile *Lockfile
	if hasRemote {
		if !forceSync {
			existing, ok, err := loadLockfile(absProjectDir)
			if err != nil {
				return ResolvedDeps{}, err
			}
			if ok && existing.ManifestHash == manifestHash {
				lockfile = existing
			}
		}

		if lockfile == nil {
			lockfile, err = resolveAndWriteLockfile(cacheDir, absProjectDir, rootManifest, manifestHash)
			if err != nil {
				return ResolvedDeps{}, err
			}
		} else {
			// Ensure locked artifacts exist in local cache (verifying SHA-256 if re-fetched).
			for _, lockedJars := range [][]LockedJar{lockfile.Maven, lockfile.TestMaven, lockfile.Processors} {
				if _, err := ensureLockedMavenJars(cacheDir, lockedJars); err != nil {
					return ResolvedDeps{}, err
				}
			}
			for _, lockedGit := range [][]LockedGit{lockfile.Git, lockfile.TestGit} {
				for _, gitDep := range lockedGit {
					if _, _, _, err := fetchGitSource(cacheDir, gitDep.URL, gitDep.Ref, gitDep.Commit, gitDep.SHA256); err != nil {
						return ResolvedDeps{}, err
					}
				}
			}
		}
	}

	// Build lookup maps for locked remote deps.
	lockedGitByRepo := make(map[string]LockedGit)
	var mavenEntries, testMavenEntries, processorEntries []DepInfo

	if lockfile != nil {
		for _, gitDep := range lockfile.Git {
			lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)] = gitDep
		}
		for _, gitDep := range lockfile.TestGit {
			if _, exists := lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)]; !exists {
				lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)] = gitDep
			}
		}
		mavenEntries = lockedJarsToDeps(cacheDir, lockfile.Maven, "maven", "maven:")
		testMavenEntries = lockedJarsToDeps(cacheDir, lockfile.TestMaven, "test-maven", "test-maven:")
		processorEntries = lockedJarsToDeps(cacheDir, lockfile.Processors, "processor", "proc:")
	}
	mavenClasspath := uniquePaths(mavenEntries)
	mavenTokens := collectTokens(mavenEntries)
	testMavenClasspath := uniquePaths(testMavenEntries)
	testMavenTokens := collectTokens(testMavenEntries)

	// Collect any local .jar annotation processors declared on the root manifest.
	for _, procName := range slices.Sorted(maps.Keys(rootManifest.Processors)) {
		spec := strings.TrimSpace(rootManifest.Processors[procName])
		if !isLocalDepSpec(absProjectDir, spec) {
			continue
		}
		localPath := resolveLocalPath(absProjectDir, spec)
		if !strings.HasSuffix(localPath, ".jar") {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s) must be a .jar file", procName, spec)
		}
		shaHex, err := hashFileSHA256(localPath)
		if err != nil {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s): %w", procName, spec, err)
		}
		usesReflection, _ := jarUsesReflection(localPath)
		processorEntries = append(processorEntries, DepInfo{
			Name:           procName,
			Kind:           "local-proc",
			Spec:           spec,
			ClasspathEntry: localPath,
			CacheToken:     "local-proc:" + shaHex,
			UsesReflection: usesReflection,
		})
	}

	// Compile source dependencies (local folders and git repos) in post-order with cycle detection.
	hasProcessors := len(processorEntries) > 0
	compiledSource := make(map[string]DepInfo)
	visiting := make(map[string]bool)
	var orderedEntries, testEntries []DepInfo
	addEntry := newDepAppender(&orderedEntries)
	addTestEntry := newDepAppender(&testEntries)

	var compileDepDir func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error)
	compileDepDir = func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error) {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return DepInfo{}, err
		}
		if cached, done := compiledSource[absDir]; done {
			info := cached
			info.Name = depName
			info.Kind = kind
			info.Spec = spec
			sink(info)
			return info, nil
		}
		if visiting[absDir] {
			return DepInfo{}, fmt.Errorf("cyclic dependency detected: %s -> %s", strings.Join(stack, " -> "), absDir)
		}
		visiting[absDir] = true
		defer delete(visiting, absDir)

		subManifest, hasSub, err := loadManifest(absDir)
		if err != nil {
			return DepInfo{}, err
		}

		var depClasspath []string
		var depTokens []string
		if strings.HasPrefix(kind, "test-") {
			depClasspath = append(depClasspath, testMavenClasspath...)
			depTokens = append(depTokens, testMavenTokens...)
		}
		depClasspath = append(depClasspath, mavenClasspath...)
		depTokens = append(depTokens, mavenTokens...)

		if hasSub {
			subClasspath, subTokens, err := resolveSourceDepMap(absDir, subManifest.Dependencies, "", lockedGitByRepo, cacheDir, hasProcessors, append(stack, absDir), compileDepDir, sink)
			if err != nil {
				return DepInfo{}, err
			}
			depClasspath = append(depClasspath, subClasspath...)
			depTokens = append(depTokens, subTokens...)
		}

		subOpts := opts
		// A root target still takes precedence when it uses javac's default.
		if subOpts.Release == "" && rootManifest.Java <= 0 {
			subOpts.Release = subManifest.javacRelease()
		}
		compileResult, err := compileTargetWithInputs(jdk, cacheDir, absDir, subOpts, BuildInputs{
			Classpath:       depClasspath,
			ClasspathTokens: depTokens,
		})
		if err != nil {
			return DepInfo{}, fmt.Errorf("compile dependency %s (%s): %w", depName, spec, err)
		}
		usesReflection, _ := classesDirUsesReflection(compileResult.ClassesDir)
		info := DepInfo{
			Name:           depName,
			Kind:           kind,
			Spec:           spec,
			ClasspathEntry: compileResult.ClassesDir,
			SourceDir:      absDir,
			ResourcesDir:   projectResourcesDir(absDir, "main"),
			CacheToken:     "dir:" + compileResult.classpathToken(hasProcessors),
			UsesReflection: usesReflection,
		}
		compiledSource[absDir] = info
		sink(info)
		return info, nil
	}

	// Mark root as visiting so a local dependency pointing back at root is detected cleanly.
	visiting[absProjectDir] = true
	if _, _, err := resolveSourceDepMap(absProjectDir, rootManifest.Dependencies, "", lockedGitByRepo, cacheDir, hasProcessors, []string{absProjectDir}, compileDepDir, addEntry); err != nil {
		return ResolvedDeps{}, err
	}
	if len(rootManifest.Test.Dependencies) > 0 {
		if _, _, err := resolveSourceDepMap(absProjectDir, rootManifest.Test.Dependencies, "test-", lockedGitByRepo, cacheDir, hasProcessors, []string{absProjectDir}, compileDepDir, addTestEntry); err != nil {
			return ResolvedDeps{}, err
		}
	}
	delete(visiting, absProjectDir)

	// Persist reflection flag back onto newly resolved git lock entries if changed.
	if lockfile != nil && (len(lockfile.Git) > 0 || len(lockfile.TestGit) > 0) {
		updated := false
		for _, slice := range [][]LockedGit{lockfile.Git, lockfile.TestGit} {
			for i, gitDep := range slice {
				if info, ok := compiledSource[gitCachedSourceDir(cacheDir, gitDep.Commit)]; ok && gitDep.UsesReflection != info.UsesReflection {
					slice[i].UsesReflection = info.UsesReflection
					updated = true
				}
			}
		}
		if updated {
			_ = saveLockfile(absProjectDir, lockfile)
		}
	}

	for _, entry := range mavenEntries {
		addEntry(entry)
	}
	for _, entry := range testMavenEntries {
		addTestEntry(entry)
	}

	return ResolvedDeps{
		Entries:          orderedEntries,
		ProcessorEntries: processorEntries,
		TestEntries:      testEntries,
	}, nil
}

func resolveSourceDepMap(
	baseDir string,
	depsMap map[string]string,
	kindPrefix string,
	lockedGitByRepo map[string]LockedGit,
	cacheDir string,
	hasProcessors bool,
	stack []string,
	compileDepDir func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error),
	addEntry func(DepInfo),
) (classpath []string, tokens []string, err error) {
	dirKind := "local-dir"
	jarKind := "local-jar"
	gitKind := "git"
	if kindPrefix != "" {
		dirKind = kindPrefix + "dir"
		jarKind = kindPrefix + "jar"
		gitKind = kindPrefix + "git"
	}

	for _, name := range slices.Sorted(maps.Keys(depsMap)) {
		spec := strings.TrimSpace(depsMap[name])
		if isLocalDepSpec(baseDir, spec) {
			localPath := resolveLocalPath(baseDir, spec)
			statInfo, statErr := os.Stat(localPath)
			if statErr != nil {
				return nil, nil, fmt.Errorf("dependency %s (%s): %w", name, spec, statErr)
			}
			if statInfo.IsDir() {
				info, err := compileDepDir(name, dirKind, spec, localPath, stack, addEntry)
				if err != nil {
					return nil, nil, err
				}
				classpath = append(classpath, info.ClasspathEntry)
				if info.ResourcesDir != "" {
					classpath = append(classpath, info.ResourcesDir)
				}
				tokens = append(tokens, info.CacheToken)
			} else if strings.HasSuffix(localPath, ".jar") {
				data, err := os.ReadFile(localPath)
				if err != nil {
					return nil, nil, err
				}
				usesReflection, _ := jarUsesReflection(localPath)
				info := DepInfo{
					Name:           name,
					Kind:           jarKind,
					Spec:           spec,
					ClasspathEntry: localPath,
					CacheToken:     localJarToken(cacheDir, localPath, data, hasProcessors),
					UsesReflection: usesReflection,
				}
				addEntry(info)
				classpath = append(classpath, info.ClasspathEntry)
				tokens = append(tokens, info.CacheToken)
			} else {
				return nil, nil, fmt.Errorf("local dependency %s (%s) must be a directory or .jar file", name, spec)
			}
			continue
		}

		gitSpec, err := parseGitSpec(spec)
		if err != nil {
			return nil, nil, fmt.Errorf("dependency %s: %w", name, err)
		}
		locked, ok := lockedGitByRepo[normalizeGitRepoKey(gitSpec.URL)]
		if !ok {
			return nil, nil, fmt.Errorf("git dependency %s (%s) missing from moka.lock; run `moka sync`", name, spec)
		}
		gitDir := gitCachedSourceDir(cacheDir, locked.Commit)
		info, err := compileDepDir(name, gitKind, gitSpec.URL+"@"+locked.Ref, gitDir, stack, addEntry)
		if err != nil {
			return nil, nil, err
		}
		classpath = append(classpath, info.ClasspathEntry)
		if info.ResourcesDir != "" {
			classpath = append(classpath, info.ResourcesDir)
		}
		tokens = append(tokens, info.CacheToken)
	}
	return classpath, tokens, nil
}

func resolveAndWriteLockfile(cacheDir, absProjectDir string, rootManifest *Manifest, manifestHash string) (*Lockfile, error) {
	// Collect all Git and Maven requirements across root, local source folders, and transitive Git source repos.
	// For Git repos referenced at multiple refs, apply Minimal Version Selection (highest required version wins).
	type gitReq struct {
		Name string
		URL  string
		Ref  string
	}
	selectedGit := make(map[string]gitReq) // normalized repo -> chosen req
	selectedTestGit := make(map[string]gitReq)
	fetchedGit := make(map[string]LockedGit)
	fetchedTestGit := make(map[string]LockedGit)
	mavenRoots := make(map[string]mavenCoord)
	testMavenRoots := make(map[string]mavenCoord)
	procRoots := make(map[string]mavenCoord)
	visitedDirs := make(map[string]bool)

	addMavenRoots := func(mavenMap map[string]string, target map[string]mavenCoord) error {
		for groupArtifact, version := range mavenMap {
			coord, err := parseMavenCoord(groupArtifact + ":" + strings.TrimSpace(version))
			if err != nil {
				return err
			}
			if existing, ok := target[coord.GA()]; !ok || compareVersions(coord.Version, existing.Version) > 0 {
				target[coord.GA()] = coord
			}
		}
		return nil
	}

	var collect func(dir string, manifest *Manifest, isTest bool) error
	collectSourceDeps := func(absDir string, depsMap map[string]string, isTest bool, errPrefix string) error {
		targetGit := selectedGit
		if isTest {
			targetGit = selectedTestGit
		}
		for _, name := range slices.Sorted(maps.Keys(depsMap)) {
			spec := strings.TrimSpace(depsMap[name])
			if isLocalDepSpec(absDir, spec) {
				localPath := resolveLocalPath(absDir, spec)
				if isExistingDir(localPath) {
					subManifest, ok, err := loadManifest(localPath)
					if err != nil {
						return err
					}
					if ok {
						if err := collect(localPath, subManifest, isTest); err != nil {
							return err
						}
					}
				}
				continue
			}

			gitSpec, err := parseGitSpec(spec)
			if err != nil {
				return fmt.Errorf("%s %s: %w", errPrefix, name, err)
			}
			repoKey := normalizeGitRepoKey(gitSpec.URL)
			if existing, ok := targetGit[repoKey]; !ok || compareVersions(gitSpec.Ref, existing.Ref) > 0 {
				targetGit[repoKey] = gitReq{Name: name, URL: gitSpec.URL, Ref: gitSpec.Ref}
			}
		}
		return nil
	}

	collect = func(dir string, manifest *Manifest, isTest bool) error {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		visitKey := absDir
		if isTest {
			visitKey = "test:" + absDir
		}
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		targetMaven := mavenRoots
		if isTest {
			targetMaven = testMavenRoots
		}
		if err := addMavenRoots(manifest.Maven, targetMaven); err != nil {
			return err
		}

		if !isTest {
			for groupArtifact, version := range manifest.Processors {
				spec := strings.TrimSpace(version)
				if isLocalDepSpec(absDir, spec) {
					continue
				}
				coord, err := parseMavenCoord(groupArtifact + ":" + spec)
				if err != nil {
					return err
				}
				if err := checkProcessorSupported(coord); err != nil {
					return err
				}
				if existing, ok := procRoots[coord.GA()]; !ok || compareVersions(coord.Version, existing.Version) > 0 {
					procRoots[coord.GA()] = coord
				}
			}
		}

		return collectSourceDeps(absDir, manifest.Dependencies, isTest, "dependency")
	}

	if err := collect(absProjectDir, rootManifest, false); err != nil {
		return nil, err
	}
	if err := addMavenRoots(rootManifest.Test.Maven, testMavenRoots); err != nil {
		return nil, err
	}
	if err := collectSourceDeps(absProjectDir, rootManifest.Test.Dependencies, true, "test dependency"); err != nil {
		return nil, err
	}

	// Iteratively fetch selected Git repos and discover any transitive Git/Maven deps in their moka.toml.
	fetchPendingGit := func(selected map[string]gitReq, fetched map[string]LockedGit, isTest bool) (bool, error) {
		progressed := false
		for _, repoKey := range slices.Sorted(maps.Keys(selected)) {
			requirement := selected[repoKey]
			if existing, ok := fetched[repoKey]; ok && existing.Ref == requirement.Ref {
				continue
			}
			commit, shaHex, gitDir, err := fetchGitSource(cacheDir, requirement.URL, requirement.Ref, "", "")
			if err != nil {
				return false, err
			}
			fetched[repoKey] = LockedGit{
				Name:   requirement.Name,
				URL:    requirement.URL,
				Ref:    requirement.Ref,
				Commit: commit,
				SHA256: shaHex,
			}
			progressed = true

			subManifest, ok, err := loadManifest(gitDir)
			if err != nil {
				return false, err
			}
			if ok {
				if err := collect(gitDir, subManifest, isTest); err != nil {
					return false, err
				}
			}
		}
		return progressed, nil
	}

	for {
		progressedMain, err := fetchPendingGit(selectedGit, fetchedGit, false)
		if err != nil {
			return nil, err
		}
		progressedTest, err := fetchPendingGit(selectedTestGit, fetchedTestGit, true)
		if err != nil {
			return nil, err
		}
		if !progressedMain && !progressedTest {
			break
		}
	}

	resolver := newMavenResolver(cacheDir)
	lockedMaven, err := resolver.resolveAll(sortedMavenCoords(mavenRoots))
	if err != nil {
		return nil, err
	}

	lockedTestMaven, err := resolveTestMavenJars(resolver, lockedMaven, testMavenRoots)
	if err != nil {
		return nil, err
	}

	lockedProcs, err := resolver.resolveAll(sortedMavenCoords(procRoots))
	if err != nil {
		return nil, err
	}

	lockfile := &Lockfile{
		Version:      lockVersion,
		ManifestHash: manifestHash,
		Git:          slices.Collect(maps.Values(fetchedGit)),
		TestGit:      slices.Collect(maps.Values(fetchedTestGit)),
		Maven:        lockedMaven,
		TestMaven:    lockedTestMaven,
		Processors:   lockedProcs,
	}
	if err := saveLockfile(absProjectDir, lockfile); err != nil {
		return nil, err
	}
	return lockfile, nil
}

func sortedMavenCoords(coordsByGA map[string]mavenCoord) []mavenCoord {
	list := slices.Collect(maps.Values(coordsByGA))
	sort.Slice(list, func(i, j int) bool { return list[i].String() < list[j].String() })
	return list
}

func resolveTestMavenJars(resolver *mavenResolver, prodJars []LockedJar, testRoots map[string]mavenCoord) ([]LockedJar, error) {
	if len(testRoots) == 0 {
		return nil, nil
	}

	resolved, err := resolver.resolveAll(sortedMavenCoords(testRoots))
	if err != nil {
		return nil, err
	}

	prodVersionByGA := make(map[string]string, len(prodJars))
	for _, jar := range prodJars {
		if coord, parseErr := parseMavenCoord(jar.Coord); parseErr == nil {
			prodVersionByGA[coord.GA()] = coord.Version
		}
	}

	// Ensure JUnit 5 Jupiter engine and JUnit Platform launcher are present whenever
	// JUnit Jupiter API or JUnit Platform engine is resolved in [test.maven].
	for pass := 0; pass < 2; pass++ {
		versionByGA := maps.Clone(prodVersionByGA)
		for _, jar := range resolved {
			if coord, parseErr := parseMavenCoord(jar.Coord); parseErr == nil {
				if existing, ok := versionByGA[coord.GA()]; !ok || compareVersions(coord.Version, existing) > 0 {
					versionByGA[coord.GA()] = coord.Version
				}
			}
		}

		addedCompanion := false
		if apiVersion, hasAPI := versionByGA["org.junit.jupiter:junit-jupiter-api"]; hasAPI {
			if _, hasEngine := versionByGA["org.junit.jupiter:junit-jupiter-engine"]; !hasEngine {
				testRoots["org.junit.jupiter:junit-jupiter-engine"] = mavenCoord{
					Group:    "org.junit.jupiter",
					Artifact: "junit-jupiter-engine",
					Version:  apiVersion,
				}
				addedCompanion = true
			}
		}
		if engineVersion, hasPlatformEngine := versionByGA["org.junit.platform:junit-platform-engine"]; hasPlatformEngine {
			if _, hasLauncher := versionByGA["org.junit.platform:junit-platform-launcher"]; !hasLauncher {
				testRoots["org.junit.platform:junit-platform-launcher"] = mavenCoord{
					Group:    "org.junit.platform",
					Artifact: "junit-platform-launcher",
					Version:  engineVersion,
				}
				addedCompanion = true
			}
		}
		if !addedCompanion {
			break
		}
		resolved, err = resolver.resolveAll(sortedMavenCoords(testRoots))
		if err != nil {
			return nil, err
		}
	}

	filtered := make([]LockedJar, 0, len(resolved))
	for _, jar := range resolved {
		coord, parseErr := parseMavenCoord(jar.Coord)
		if parseErr == nil {
			if prodVersion, exists := prodVersionByGA[coord.GA()]; exists && compareVersions(prodVersion, coord.Version) >= 0 {
				continue
			}
		}
		filtered = append(filtered, jar)
	}
	return filtered, nil
}
