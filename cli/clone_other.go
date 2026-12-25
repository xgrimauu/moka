//go:build !darwin

package main

import "errors"

// cloneTree has no single-call directory clone outside macOS; copyTree copies the files instead.
func cloneTree(srcDir, dstDir string) error {
	return errors.ErrUnsupported
}
