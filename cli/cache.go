package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

const cacheFormatVersion = "moka-cache-v7"

type sourceFile struct {
	AbsPath string
	RelPath string
	Bytes   []byte
}

type CacheMeta struct {
	SourceName  string          `json:"source_name"`
	MainClasses []MainCandidate `json:"main_classes"`
	ABI         string          `json:"abi,omitempty"`
	Outputs     string          `json:"outputs_sha256"`
}

func resolveCacheDir() (string, error) {
	if envCacheDir := os.Getenv("MOKA_CACHE_DIR"); envCacheDir != "" {
		if err := os.MkdirAll(envCacheDir, 0o755); err != nil {
			return "", fmt.Errorf("create MOKA_CACHE_DIR %q: %w", envCacheDir, err)
		}
		return envCacheDir, nil
	}

	if userCacheDir, err := os.UserCacheDir(); err == nil && userCacheDir != "" {
		cacheDir := filepath.Join(userCacheDir, "moka")
		if err := os.MkdirAll(cacheDir, 0o755); err == nil {
			return cacheDir, nil
		}
	}

	fallbackDir := filepath.Join(os.TempDir(), fmt.Sprintf("moka-cache-%d", os.Getuid()))
	if err := os.MkdirAll(fallbackDir, 0o755); err != nil {
		return "", fmt.Errorf("create cache dir %q: %w", fallbackDir, err)
	}
	return fallbackDir, nil
}

func writeHashField(w io.Writer, value string) {
	_, _ = io.WriteString(w, strconv.Itoa(len(value)))
	_, _ = w.Write([]byte{':'})
	_, _ = io.WriteString(w, value)
	_, _ = w.Write([]byte{0})
}

func writeHashBytes(w io.Writer, value []byte) {
	_, _ = io.WriteString(w, strconv.Itoa(len(value)))
	_, _ = w.Write([]byte{':'})
	_, _ = w.Write(value)
	_, _ = w.Write([]byte{0})
}

func computeBuildKey(jdk JDK, sources []sourceFile, options CompileOptions, classpathTokens ...string) string {
	hasher := sha256.New()
	writeHashField(hasher, cacheFormatVersion)
	writeHashField(hasher, jdk.Fingerprint)
	writeHashField(hasher, options.Release)
	writeHashField(hasher, strconv.FormatBool(options.EnablePreview))
	writeHashField(hasher, strconv.Itoa(len(classpathTokens)))
	for _, token := range classpathTokens {
		writeHashField(hasher, token)
	}
	writeHashField(hasher, strconv.Itoa(len(sources)))
	for _, source := range sources {
		writeHashField(hasher, source.RelPath)
		writeHashBytes(hasher, source.Bytes)
	}

	sum := hasher.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func buildCacheEntryDir(cacheDir, buildKey string) string {
	return filepath.Join(cacheDir, "builds", buildKey)
}

// WalkDir visits paths in lexical order. Include generated resources as well
// as classes so a cache hit represents the complete compiler output. With
// outputs set, the files read are returned too.
func hashOutputs(dir, abi string, outputs *[]sourceFile) (string, error) {
	h := sha256.New()
	writeHashField(h, abi)
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if path == dir || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected compiler output: %s", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		writeHashField(h, path[len(dir)+1:])
		writeHashBytes(h, data)
		if outputs != nil {
			*outputs = append(*outputs, sourceFile{AbsPath: path, Bytes: data})
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashOutputFiles hashes files that hashOutputs returned for dir, in that order, as hashOutputs does.
func hashOutputFiles(dir, abi string, files []sourceFile) string {
	h := sha256.New()
	writeHashField(h, abi)
	for _, file := range files {
		writeHashField(h, file.AbsPath[len(dir)+1:])
		writeHashBytes(h, file.Bytes)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func loadCacheEntry(entryDir string, outputs *[]sourceFile) (CacheMeta, string, bool) {
	classesDir := filepath.Join(entryDir, "classes")
	rawMeta, err := os.ReadFile(filepath.Join(entryDir, "meta.json"))
	if err != nil {
		return CacheMeta{}, "", false
	}
	var meta CacheMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil || meta.Outputs == "" {
		return CacheMeta{}, "", false
	}
	if digest, err := hashOutputs(classesDir, meta.ABI, outputs); err != nil || digest != meta.Outputs {
		return CacheMeta{}, "", false
	}
	return meta, classesDir, true
}

func commitCacheEntry(cacheDir, tempDir, entryDir string, meta CacheMeta, overwrite bool) error {
	// An incremental build sets the digest from the bytes it validated and compiled.
	if meta.Outputs == "" {
		digest, err := hashOutputs(filepath.Join(tempDir, "classes"), meta.ABI, nil)
		if err != nil {
			return fmt.Errorf("hash compiler outputs: %w", err)
		}
		meta.Outputs = digest
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("encode cache metadata: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tempDir, "meta.json"), rawMeta, 0o644); err != nil {
		return fmt.Errorf("write cache metadata: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(entryDir), 0o755); err != nil {
		return fmt.Errorf("create cache builds dir: %w", err)
	}

	if _, err := os.Lstat(entryDir); err == nil {
		if !overwrite {
			if _, _, valid := loadCacheEntry(entryDir, nil); valid {
				return os.RemoveAll(tempDir)
			}
		}
		// Move damaged entries aside only once a replacement is ready.
		old := tempDir + "-old"
		if err := os.Rename(entryDir, old); err == nil {
			defer os.RemoveAll(old)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("replace cache entry: %w", err)
		}
	}

	if err := os.Rename(tempDir, entryDir); err != nil {
		if _, _, ok := loadCacheEntry(entryDir, nil); ok {
			_ = os.RemoveAll(tempDir)
			return nil
		}
		return fmt.Errorf("commit cache entry: %w", err)
	}
	return nil
}
